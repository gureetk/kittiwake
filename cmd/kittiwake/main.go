// Command kittiwake watches IMAP mailboxes and tells a phone about new mail.
//
// It logs each new message it sees. For an account with wake signals
// switched on it tells a mail app to check its mailbox, and for one with
// notifications switched on it publishes a notification for the ntfy app to
// show. An account with JMAP switched on is served to JMAP mail apps.
//
// "kittiwake key generate" makes the key that the index of JMAP mode is
// encrypted with, and "kittiwake device add|list|remove" manages the
// passwords devices sign in to JMAP mode with.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/gureetk/kittiwake/internal/config"
	"github.com/gureetk/kittiwake/internal/imapwatch"
	"github.com/gureetk/kittiwake/internal/notify"
	"github.com/gureetk/kittiwake/internal/push"
	"github.com/gureetk/kittiwake/internal/wake"
)

// version can be set at build time with -ldflags "-X main.version=...".
var version string

// testOnly holds settings that nothing but the tests change. The program
// itself always checks servers against the certificates the system trusts,
// and keeps the usual pause between wake signals.
var testOnly struct {
	tlsConfig *tls.Config   // trusts the test servers' certificates
	wakeGap   time.Duration // a shorter pause between wake signals
	pushMerge time.Duration // a shorter wait before telling JMAP clients of a change
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Once the first signal has started a clean shutdown, a second one
	// should end the process at once, so hand signals back to the system.
	context.AfterFunc(ctx, stop)

	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// run is the whole program. It returns the exit code: 0 after a clean stop,
// 1 for a problem with the configuration, 2 for a problem with the command
// line.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("kittiwake", flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "kittiwake.toml", "path to the configuration file")
	logLevel := flags.String("log-level", "info", "how much to log: debug, info, warn or error")
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		fmt.Fprintf(stderr, "kittiwake: unknown log level %q\n", *logLevel)
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, "kittiwake", buildVersion())
		return 0
	}

	if flags.NArg() > 0 && flags.Arg(0) != "key" && flags.Arg(0) != "device" {
		fmt.Fprintf(stderr, "kittiwake: unexpected argument %q\n", flags.Arg(0))
		return 2
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "kittiwake: %v\n", err)
		return 1
	}
	if flags.NArg() > 0 {
		return command(ctx, cfg, flags.Args(), stdout, stderr)
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
	for _, warning := range cfg.Warnings() {
		logger.Warn(warning)
	}

	sender, err := push.NewSender(push.Options{AllowedHosts: cfg.Push.AllowedHosts, TLSConfig: testOnly.tlsConfig})
	if err != nil {
		fmt.Fprintf(stderr, "kittiwake: %v\n", err)
		return 1
	}

	var (
		watchers  []*imapwatch.Watcher
		wakers    []*wake.Waker
		notifiers []*notify.Notifier
		jmapSvc   *jmapService
	)
	for _, acct := range cfg.Accounts {
		if acct.JMAPEnabled() && jmapSvc == nil {
			if jmapSvc, err = newJMAP(cfg, sender, logger); err != nil {
				fmt.Fprintf(stderr, "kittiwake: %v\n", err)
				return 1
			}
			defer jmapSvc.close()
		}
	}
	for _, acct := range cfg.Accounts {
		// A secret that cannot be read, or an address that may not be used,
		// is better reported now than when the first mail arrives.
		if _, err := acct.Password(); err != nil {
			fmt.Fprintf(stderr, "kittiwake: account %q: %v\n", acct.Name, err)
			return 1
		}
		var waker *wake.Waker
		if acct.WakeEnabled() {
			waker, err = newWaker(acct, sender, logger)
			if err != nil {
				fmt.Fprintf(stderr, "kittiwake: account %q: %v\n", acct.Name, err)
				return 1
			}
			wakers = append(wakers, waker)
			logger.Info("wake signals on", "account", acct.Name)
		}
		var notifier *notify.Notifier
		// How many messages arriving together the watchers describe. It
		// stays at zero, and nothing of any message is read, unless
		// notifications are set to show some of it.
		details := 0
		if acct.NotifyEnabled() {
			notifier, err = newNotifier(acct, sender, logger)
			if err != nil {
				fmt.Fprintf(stderr, "kittiwake: account %q: %v\n", acct.Name, err)
				return 1
			}
			notifiers = append(notifiers, notifier)
			details = notifier.Details()
			logger.Info("notifications on", "account", acct.Name, "content", acct.Notify.Level().String())
		}
		for _, folder := range acct.Watch {
			w, err := imapwatch.New(imapwatch.Options{
				Account:   acct.Name,
				Addr:      acct.IMAP,
				Username:  acct.Username,
				Password:  acct.Password,
				Folder:    folder,
				OnEvent:   onEvent(logger, waker, notifier, jmapSvc.trigger),
				Changes:   acct.JMAPEnabled(),
				Details:   details,
				Logger:    logger,
				TLSConfig: testOnly.tlsConfig,
			})
			if err != nil {
				fmt.Fprintf(stderr, "kittiwake: account %q: %v\n", acct.Name, err)
				return 1
			}
			watchers = append(watchers, w)
		}
	}

	logger.Info("kittiwake started", "version", buildVersion(), "folders", len(watchers))

	// What tells the phone stops after the watchers, so that mail seen just
	// before a shutdown is still passed on.
	tellCtx, stopTelling := context.WithCancel(context.Background())
	defer stopTelling()
	var watching, telling sync.WaitGroup
	for _, w := range wakers {
		telling.Add(1)
		go func() {
			defer telling.Done()
			w.Run(tellCtx)
		}()
	}
	for _, n := range notifiers {
		telling.Add(1)
		go func() {
			defer telling.Done()
			n.Run(tellCtx)
		}()
	}
	for _, w := range watchers {
		watching.Add(1)
		go func() {
			defer watching.Done()
			w.Run(ctx)
		}()
	}
	if jmapSvc != nil {
		watching.Add(1)
		go func() {
			defer watching.Done()
			jmapSvc.run(ctx, logger)
		}()
	}
	<-ctx.Done()
	logger.Info("stopping")
	watching.Wait()
	stopTelling()
	telling.Wait()
	logger.Info("stopped")
	return 0
}

// newWaker sets up wake signals for an account. The address is read and
// checked here, so that a mistake shows at start-up.
func newWaker(acct config.Account, sender *push.Sender, logger *slog.Logger) (*wake.Waker, error) {
	address, err := acct.Wake.Address()
	if err != nil {
		return nil, fmt.Errorf("wake address: %w", err)
	}
	if err := sender.Check(address); err != nil {
		var host *push.HostError
		if errors.As(err, &host) {
			return nil, fmt.Errorf("wake address: %w; add %q to allowed_hosts under [push]", err, host.Host)
		}
		return nil, fmt.Errorf("wake address: %w", err)
	}
	return wake.New(wake.Options{
		Account: acct.Name,
		Address: acct.Wake.Address,
		Sender:  sender,
		Logger:  logger,
		MinGap:  testOnly.wakeGap,
	})
}

// newNotifier sets up notifications for an account. The address and the
// token are read and checked here, so that a mistake shows at start-up.
func newNotifier(acct config.Account, sender *push.Sender, logger *slog.Logger) (*notify.Notifier, error) {
	opts := notify.Options{
		Account: acct.Name,
		Address: acct.Notify.Address,
		Content: acct.Notify.Level(),
		Sender:  sender,
		Logger:  logger,
	}
	if acct.Notify.HasToken() {
		opts.Token = acct.Notify.Token
	}
	notifier, err := notify.New(opts)
	if err != nil {
		return nil, err
	}
	if err := notifier.Check(); err != nil {
		var host *push.HostError
		if errors.As(err, &host) {
			return nil, fmt.Errorf("%w; add %q to allowed_hosts under [push]", err, host.Host)
		}
		return nil, err
	}
	return notifier, nil
}

// onEvent returns what is done with a watcher's events. New mail goes in the
// event log, one line per batch, naming the messages by UID and nothing
// else, and is handed to the notifier if there is one. New mail and a
// Resync wake the mail app: a Resync means mail may have arrived unseen.
// Every event, a Changed one included, brings the folder's JMAP index up to
// date.
//
// A Resync brings no notification. There is nothing to say about mail that
// may or may not have arrived. A Changed event, a deletion or a change of
// flags, brings neither a notification nor a wake signal.
func onEvent(logger *slog.Logger, waker *wake.Waker, notifier *notify.Notifier, index func(account, folder string)) func(imapwatch.Event) {
	return func(e imapwatch.Event) {
		index(e.Account, e.Folder)
		if e.Kind == imapwatch.Changed {
			return
		}
		if e.Kind == imapwatch.NewMail && len(e.UIDs) > 0 {
			logger.Info("new mail",
				"account", e.Account,
				"folder", e.Folder,
				"count", len(e.UIDs),
				"first_uid", e.UIDs[0],
				"last_uid", e.UIDs[len(e.UIDs)-1],
			)
			if notifier != nil {
				mails := make([]notify.Mail, len(e.Messages))
				for i, m := range e.Messages {
					mails[i] = notify.Mail{FromName: m.FromName, FromAddress: m.FromAddress, Subject: m.Subject}
				}
				notifier.Add(len(e.UIDs), mails)
			}
		}
		if waker != nil {
			waker.Trigger()
		}
	}
}

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "unknown"
}
