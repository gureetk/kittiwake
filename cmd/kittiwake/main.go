// Command kittiwake watches IMAP mailboxes and reports new mail.
//
// At this stage it logs each new message it sees. Sending push notifications
// builds on that and comes next.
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

	"github.com/gureetk/kittiwake/internal/config"
	"github.com/gureetk/kittiwake/internal/imapwatch"
)

// version can be set at build time with -ldflags "-X main.version=...".
var version string

// testTLS is nil except in tests, which use it to trust a test server's
// certificate. The program itself always checks a mail server against the
// certificates the system trusts.
var testTLS *tls.Config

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

	var watchers []*imapwatch.Watcher
	for _, acct := range cfg.Accounts {
		// A secret that cannot be read is better reported now than after
		// the first connection attempt.
		if _, err := acct.Password(); err != nil {
			fmt.Fprintf(stderr, "kittiwake: account %q: %v\n", acct.Name, err)
			return 1
		}
		for _, folder := range acct.Watch {
			w, err := imapwatch.New(imapwatch.Options{
				Account:   acct.Name,
				Addr:      acct.IMAP,
				Username:  acct.Username,
				Password:  acct.Password,
				Folder:    folder,
				OnEvent:   logEvent(logger),
				Logger:    logger,
				TLSConfig: testTLS,
			})
			if err != nil {
				fmt.Fprintf(stderr, "kittiwake: account %q: %v\n", acct.Name, err)
				return 1
			}
			watchers = append(watchers, w)
		}
	}

	logger.Info("kittiwake started", "version", buildVersion(), "folders", len(watchers))
	var wg sync.WaitGroup
	for _, w := range watchers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.Run(ctx)
		}()
	}
	<-ctx.Done()
	logger.Info("stopping")
	wg.Wait()
	logger.Info("stopped")
	return 0
}

// logEvent returns the event log: one line per batch of new mail, naming
// the messages by UID and nothing else.
func logEvent(logger *slog.Logger) func(imapwatch.Event) {
	return func(e imapwatch.Event) {
		logger.Info("new mail",
			"account", e.Account,
			"folder", e.Folder,
			"count", len(e.UIDs),
			"first_uid", e.UIDs[0],
			"last_uid", e.UIDs[len(e.UIDs)-1],
		)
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
