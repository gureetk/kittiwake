package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"text/tabwriter"
	"time"

	"github.com/gureetk/kittiwake/internal/config"
	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/jmapmail"
	"github.com/gureetk/kittiwake/internal/jmappush"
	"github.com/gureetk/kittiwake/internal/mailsync"
	"github.com/gureetk/kittiwake/internal/push"
	"github.com/gureetk/kittiwake/internal/smtpsend"
	"github.com/gureetk/kittiwake/internal/store"
)

// openIndex opens the index the configuration names, with its key.
func openIndex(cfg *config.Config) (*store.Store, error) {
	if cfg.JMAP == nil {
		return nil, errors.New("the configuration has no [jmap] section")
	}
	text, err := cfg.JMAP.IndexKey()
	if err != nil {
		return nil, fmt.Errorf("jmap: index key: %w", err)
	}
	key, err := store.ParseKey(text)
	if err != nil {
		return nil, fmt.Errorf("jmap: index key: %w; make one with \"kittiwake key generate\"", err)
	}
	st, err := store.Open(cfg.JMAP.Index, key)
	if err != nil {
		return nil, fmt.Errorf("jmap: index %s: %w", cfg.JMAP.Index, err)
	}
	return st, nil
}

// jmapService is everything JMAP mode runs.
type jmapService struct {
	index    *store.Store
	readers  []*imapread.Reader
	sources  []*jmapmail.Source
	syncers  map[string]*mailsync.Syncer // by account name
	pusher   *jmappush.Pusher
	listener net.Listener
	http     *http.Server
}

// newJMAP sets up JMAP mode for the accounts that have it, and starts
// listening, so that a port in use shows at start-up. Nothing is served
// until run. Push messages for JMAP clients go out through sender.
func newJMAP(cfg *config.Config, sender *push.Sender, logger *slog.Logger) (*jmapService, error) {
	svc := &jmapService{syncers: make(map[string]*mailsync.Syncer)}
	var err error
	if svc.index, err = openIndex(cfg); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			svc.close()
		}
	}()

	var accounts []*jmap.Account
	for _, acct := range cfg.Accounts {
		if !acct.JMAPEnabled() {
			continue
		}
		idx, err := svc.index.Account(context.Background(), acct.Name)
		if err != nil {
			return nil, fmt.Errorf("account %q: %w", acct.Name, err)
		}
		reader, err := imapread.New(imapread.Options{
			Account: acct.Name, Addr: acct.IMAP, Username: acct.Username, Password: acct.Password,
			Logger: logger, TLSConfig: testOnly.tlsConfig,
		})
		if err != nil {
			return nil, fmt.Errorf("account %q: %w", acct.Name, err)
		}
		// The syncer reads over a connection of its own. What apps ask for
		// is read over the reader's two, and an app that takes its time
		// over a download holds one of them for as long. A syncer that
		// shared them would, with both held, stop following the mailbox,
		// and nothing would be pushed.
		syncReader := reader.Apart(1)
		svc.readers = append(svc.readers, reader, syncReader)
		syncer, err := mailsync.New(mailsync.Options{Account: acct.Name, Index: idx, Reader: syncReader, Logger: logger})
		if err != nil {
			return nil, fmt.Errorf("account %q: %w", acct.Name, err)
		}
		svc.syncers[acct.Name] = syncer
		if err := idx.SyncIdentities(context.Background(), acct.JMAP.Addresses, acct.JMAP.Name); err != nil {
			return nil, fmt.Errorf("account %q: identities: %w", acct.Name, err)
		}
		var mailer jmapmail.Sender
		if acct.SMTP != "" {
			mode := smtpsend.TLSByPort
			switch acct.SMTPTLS {
			case "implicit":
				mode = smtpsend.TLSImplicit
			case "starttls":
				mode = smtpsend.TLSStartTLS
			}
			s, err := smtpsend.New(smtpsend.Options{
				Account: acct.Name, Addr: acct.SMTP, TLS: mode, Username: acct.Username, Password: acct.Password,
				Logger: logger, TLSConfig: testOnly.tlsConfig,
			})
			if err != nil {
				return nil, fmt.Errorf("account %q: smtp: %w", acct.Name, err)
			}
			mailer = s
		}
		source := &jmapmail.Source{
			Index: idx, Reader: reader, Writer: imapread.NewWriter(reader),
			Stale: syncer.Trigger, Changed: syncer.TriggerFolder,
			SyncFolders: syncer.SyncFolders, ChangeFolders: syncer.ChangeFolders,
			Addresses: acct.JMAP.Addresses, Sender: mailer, Logger: logger.With("account", acct.Name),
			Quotas: reader.Quotas,
		}
		svc.sources = append(svc.sources, source)
		accounts = append(accounts, &jmap.Account{
			Name: acct.Name, Username: acct.Username, Index: idx,
			Capabilities: jmapmail.AccountCapabilities(jmap.DefaultLimits), Data: source,
		})
	}

	server, err := jmap.New(jmap.Options{PublicURL: cfg.JMAP.PublicURL, Accounts: accounts, Logger: logger})
	if err != nil {
		return nil, err
	}
	jmapmail.Register(server)
	svc.pusher, err = jmappush.New(jmappush.Options{
		Server: server, Accounts: accounts, Sender: sender,
		AllowPlaintext: cfg.JMAP.AllowPlaintextPush, Logger: logger, Merge: testOnly.pushMerge,
	})
	if err != nil {
		return nil, err
	}
	if svc.listener, err = net.Listen("tcp", cfg.JMAP.Listen); err != nil {
		return nil, fmt.Errorf("jmap: %w", err)
	}
	svc.http = &http.Server{
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}
	ok = true
	return svc, nil
}

// run serves JMAP, keeps the index up to date and tells clients of
// changes until ctx is cancelled, then stops serving, waiting a moment for
// requests under way.
func (svc *jmapService) run(ctx context.Context, logger *slog.Logger) {
	done := make(chan struct{})
	for _, s := range svc.syncers {
		go func() {
			s.Run(ctx)
			done <- struct{}{}
		}()
	}
	pushed := make(chan struct{})
	go func() {
		// It also ends the event streams, which shutting the server down
		// would otherwise wait for.
		svc.pusher.Run(ctx)
		close(pushed)
	}()
	served := make(chan error, 1)
	go func() { served <- svc.http.Serve(svc.listener) }()
	logger.Info("jmap on", "listen", svc.listener.Addr().String(), "accounts", len(svc.syncers))

	select {
	case <-ctx.Done():
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("the JMAP server stopped", "error", err)
		}
		<-ctx.Done()
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.http.Shutdown(shutdown); err != nil {
		svc.http.Close()
	}
	// A request that was cut off there may be sending a message, which
	// goes on without its client. The index and the connections to the
	// mail server stay until it has done; a send has its own time limits.
	for _, src := range svc.sources {
		src.Finish()
	}
	for range svc.syncers {
		<-done
	}
	<-pushed
}

// trigger asks for a folder's index to be brought up to date, as when its
// watcher has seen new mail or a change.
func (svc *jmapService) trigger(account, folder string) {
	if svc == nil {
		return
	}
	if s, ok := svc.syncers[account]; ok {
		s.TriggerFolder(folder)
	}
}

func (svc *jmapService) close() {
	if svc.listener != nil {
		svc.listener.Close()
	}
	for _, r := range svc.readers {
		r.Close()
	}
	if svc.index != nil {
		svc.index.Close()
	}
}

// command carries out "key ..." and "device ...". It returns the exit code.
func command(ctx context.Context, cfg *config.Config, args []string, stdout, stderr io.Writer) int {
	usage := func() int {
		fmt.Fprint(stderr, `usage:
  kittiwake [-config FILE] key generate
  kittiwake [-config FILE] device add ACCOUNT DEVICE
  kittiwake [-config FILE] device list ACCOUNT
  kittiwake [-config FILE] device remove ACCOUNT DEVICE
`)
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "kittiwake: %v\n", err)
		return 1
	}
	switch {
	case len(args) == 2 && args[0] == "key" && args[1] == "generate":
		if cfg.JMAP == nil {
			return fail(errors.New("the configuration has no [jmap] section"))
		}
		if cfg.JMAP.IndexKeyFile == "" {
			// The key goes in an environment variable, which only the
			// operator can set.
			fmt.Fprintln(stdout, store.NewKey().Encode())
			fmt.Fprintf(stderr, "set %s to the key above\n", cfg.JMAP.IndexKeyEnv)
			return 0
		}
		if err := store.WriteKeyFile(cfg.JMAP.IndexKeyFile); err != nil {
			return fail(fmt.Errorf("writing the index key: %w", err))
		}
		fmt.Fprintf(stdout, "wrote a new index key to %s\n", cfg.JMAP.IndexKeyFile)
		return 0
	case len(args) >= 2 && args[0] == "device":
	default:
		return usage()
	}

	sub, name := args[1], ""
	switch {
	case (sub == "add" || sub == "remove") && len(args) == 4:
		name = args[3]
	case sub == "list" && len(args) == 3:
	default:
		return usage()
	}
	var acct *config.Account
	for i := range cfg.Accounts {
		if cfg.Accounts[i].Name == args[2] {
			acct = &cfg.Accounts[i]
		}
	}
	if acct == nil || !acct.JMAPEnabled() {
		return fail(fmt.Errorf("no account %q with [account.jmap]", args[2]))
	}
	st, err := openIndex(cfg)
	if err != nil {
		return fail(err)
	}
	defer st.Close()
	idx, err := st.Account(ctx, acct.Name)
	if err != nil {
		return fail(err)
	}

	switch sub {
	case "add":
		password, err := idx.AddDevice(ctx, name)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stderr, "In the app on %s, sign in with the username %s and this password. It is shown only now.\n", name, acct.Username)
		fmt.Fprintln(stdout, password)
	case "list":
		devices, err := idx.Devices(ctx)
		if err != nil {
			return fail(err)
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "DEVICE\tADDED\tLAST SIGN-IN")
		for _, d := range devices {
			last := "never"
			if !d.LastUsed.IsZero() {
				last = d.LastUsed.Local().Format("2006-01-02 15:00")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\n", d.Name, d.Created.Local().Format("2006-01-02"), last)
		}
		tw.Flush()
	case "remove":
		if err := idx.RemoveDevice(ctx, name); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "removed %s; it can no longer sign in\n", name)
	}
	return 0
}
