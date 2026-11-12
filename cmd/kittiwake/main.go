// Command kittiwake watches IMAP mailboxes and tells a phone about new mail.
//
// At this stage it logs each new message it sees and, for an account with
// wake signals switched on, tells a mail app to check its mailbox.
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
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "kittiwake: unexpected argument %q\n", flags.Arg(0))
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

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "kittiwake: %v\n", err)
		return 1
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
		watchers []*imapwatch.Watcher
		wakers   []*wake.Waker
	)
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
		for _, folder := range acct.Watch {
			w, err := imapwatch.New(imapwatch.Options{
				Account:   acct.Name,
				Addr:      acct.IMAP,
				Username:  acct.Username,
				Password:  acct.Password,
				Folder:    folder,
				OnEvent:   onEvent(logger, waker),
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

	// The wakers stop after the watchers, so that mail seen just before a
	// shutdown still gets its signal.
	wakeCtx, stopWakers := context.WithCancel(context.Background())
	defer stopWakers()
	var watching, waking sync.WaitGroup
	for _, w := range wakers {
		waking.Add(1)
		go func() {
			defer waking.Done()
			w.Run(wakeCtx)
		}()
	}
	for _, w := range watchers {
		watching.Add(1)
		go func() {
			defer watching.Done()
			w.Run(ctx)
		}()
	}
	<-ctx.Done()
	logger.Info("stopping")
	watching.Wait()
	stopWakers()
	waking.Wait()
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

// onEvent returns what is done with a watcher's events. New mail goes in the
// event log, one line per batch, naming the messages by UID and nothing
// else. And any event is a reason to wake the mail app: a Resync means mail
// may have arrived unseen.
func onEvent(logger *slog.Logger, waker *wake.Waker) func(imapwatch.Event) {
	return func(e imapwatch.Event) {
		if e.Kind == imapwatch.NewMail && len(e.UIDs) > 0 {
			logger.Info("new mail",
				"account", e.Account,
				"folder", e.Folder,
				"count", len(e.UIDs),
				"first_uid", e.UIDs[0],
				"last_uid", e.UIDs[len(e.UIDs)-1],
			)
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
