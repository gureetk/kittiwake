package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gureetk/kittiwake/internal/imaptest"
	"github.com/gureetk/kittiwake/internal/pushtest"
)

// lockedBuffer collects output written from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// wakeSecret is the part of a wake address that must stay out of the logs.
const wakeSecret = "/upS3cretTopicName?up=1"

// The whole program against test servers: it reads its configuration,
// watches every listed folder, logs new mail, sends wake signals and stops
// cleanly.
func TestRun(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.CreateFolder("Lists")
	endpoint := pushtest.NewEndpoint(t)

	trust := srv.TLSConfig()
	trust.RootCAs.AddCert(endpoint.Certificate())
	testOnly.tlsConfig = trust
	testOnly.wakeGap = 20 * time.Millisecond
	t.Cleanup(func() {
		testOnly.tlsConfig = nil
		testOnly.wakeGap = 0
	})

	configPath := writeFile(t, "kittiwake.toml", fmt.Sprintf(`
[push]
allowed_hosts = [%q]

[[account]]
name = "test"
imap = %q
username = %q
password_file = %q
watch = ["INBOX", "Lists"]

  [account.wake]
  url_file = %q
`, endpoint.Host(), srv.Addr(), imaptest.Username,
		writeFile(t, "password", imaptest.Password+"\n"),
		writeFile(t, "wake-url", endpoint.Address(wakeSecret)+"\n")))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr lockedBuffer
	exit := make(chan int, 1)
	go func() { exit <- run(ctx, []string{"-config", configPath}, io.Discard, &stderr) }()

	waitFor(t, &stderr, "both folders to be watched", func(log string) bool {
		return strings.Count(log, "msg=watching") == 2 && srv.Idles() >= 2
	})
	// Starting to watch is itself a reason for a signal: mail may have
	// arrived while nothing was watching.
	waitFor(t, &stderr, "the first wake signal", func(string) bool { return len(endpoint.Requests()) >= 1 })
	// Let the signals from starting up settle, so that the next one can
	// only be for the new mail.
	settled := 0
	waitFor(t, &stderr, "the wake signals from starting up", func(string) bool {
		time.Sleep(100 * time.Millisecond)
		before := settled
		settled = len(endpoint.Requests())
		return settled == before
	})

	uid := srv.Deliver("Lists")
	want := fmt.Sprintf(`msg="new mail" account=test folder=Lists count=1 first_uid=%d last_uid=%d`, uid, uid)
	waitFor(t, &stderr, "the new mail to be logged", func(log string) bool {
		return strings.Contains(log, want)
	})
	waitFor(t, &stderr, "a wake signal for the new mail", func(string) bool { return len(endpoint.Requests()) > settled })

	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit code %d after a clean stop, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the program did not stop")
	}

	for _, got := range endpoint.Requests() {
		if got.Method != "POST" || got.Path+"?"+got.Query != wakeSecret || got.Body != "wake" {
			t.Errorf("got %s %s?%s with body %q, want a wake signal to the configured address", got.Method, got.Path, got.Query, got.Body)
		}
	}
	log := stderr.String()
	if !strings.Contains(log, "msg=stopped") {
		t.Errorf("no final log line:\n%s", log)
	}
	for _, private := range []string{imaptest.Password, imaptest.Username, "S3cret", "upS3cretTopicName"} {
		if strings.Contains(log, private) {
			t.Errorf("the log contains %q", private)
		}
	}
}

// The topic and the token for notifications must stay out of the logs too.
const (
	notifyTopic = "mail-S3cretTopic"
	notifyToken = "tk_S3cretAccessToken"
)

// published is the body of a notification as ntfy takes it.
type published struct {
	Topic   string `json:"topic"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

// notifications returns the notifications among the requests an endpoint
// has received, leaving out wake signals, which go to an address of their
// own.
func notifications(t *testing.T, endpoint *pushtest.Endpoint) []published {
	t.Helper()
	var all []published
	for _, req := range endpoint.Requests() {
		if req.Path != "/" {
			continue
		}
		var p published
		if err := json.Unmarshal([]byte(req.Body), &p); err != nil {
			t.Fatalf("the body %q is not a notification: %v", req.Body, err)
		}
		if req.Method != "POST" || p.Topic != notifyTopic || req.Header.Get("X-Firebase") != "no" {
			t.Errorf("got %s with body %s and X-Firebase %q, want a POST for topic %s that keeps clear of Firebase",
				req.Method, req.Body, req.Header.Get("X-Firebase"), notifyTopic)
		}
		all = append(all, p)
	}
	return all
}

// The whole program with notifications on, at each content level, and with
// wake signals on beside them at one.
func TestRunNotifies(t *testing.T) {
	tests := []struct {
		name    string
		content string // as set in the configuration, or empty to leave it out
		wake    bool
		token   bool
		want    published
		reads   bool // whether anything of a message is read
	}{
		{
			name: "showing nothing, by default",
			want: published{notifyTopic, "New mail", "1 new message"},
		},
		{
			name:    "showing nothing, as asked",
			content: "none",
			want:    published{notifyTopic, "New mail", "1 new message"},
		},
		{
			name:    "showing the sender",
			content: "sender",
			want:    published{notifyTopic, "Alice Example", "New mail"},
			reads:   true,
		},
		{
			name:    "showing sender and subject, with a token and wake signals",
			content: "sender+subject",
			wake:    true,
			token:   true,
			want:    published{notifyTopic, "Alice Example", "Lunch on Friday?"},
			reads:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := imaptest.NewServer(t)
			endpoint := pushtest.NewEndpoint(t)

			trust := srv.TLSConfig()
			trust.RootCAs.AddCert(endpoint.Certificate())
			testOnly.tlsConfig = trust
			testOnly.wakeGap = 20 * time.Millisecond
			t.Cleanup(func() {
				testOnly.tlsConfig = nil
				testOnly.wakeGap = 0
			})

			config := fmt.Sprintf("[push]\nallowed_hosts = [%q]\n\n[[account]]\nname = \"test\"\nimap = %q\nusername = %q\npassword_file = %q\n",
				endpoint.Host(), srv.Addr(), imaptest.Username, writeFile(t, "password", imaptest.Password+"\n"))
			if tt.wake {
				config += fmt.Sprintf("\n[account.wake]\nurl_file = %q\n", writeFile(t, "wake-url", endpoint.Address(wakeSecret)+"\n"))
			}
			config += fmt.Sprintf("\n[account.notify]\nurl_file = %q\n", writeFile(t, "ntfy-url", endpoint.Address("/"+notifyTopic)+"\n"))
			level := "none"
			if tt.content != "" {
				level = tt.content
				config += fmt.Sprintf("content = %q\n", tt.content)
			}
			if tt.token {
				config += fmt.Sprintf("token_file = %q\n", writeFile(t, "ntfy-token", notifyToken+"\n"))
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stderr lockedBuffer
			exit := make(chan int, 1)
			go func() {
				exit <- run(ctx, []string{"-config", writeFile(t, "kittiwake.toml", config), "-log-level", "debug"}, io.Discard, &stderr)
			}()

			waitFor(t, &stderr, "the inbox to be watched", func(log string) bool {
				return strings.Contains(log, "msg=watching") && srv.Idles() >= 1
			})
			if tt.wake {
				waitFor(t, &stderr, "the wake signal from starting up", func(string) bool { return len(endpoint.Requests()) >= 1 })
			}

			uid := srv.DeliverMessage("INBOX", "From: Alice Example <alice@example.org>\r\nSubject: Lunch on Friday?\r\n\r\nSee you there.\r\n")
			waitFor(t, &stderr, "the notification", func(string) bool { return len(notifications(t, endpoint)) >= 1 })
			if tt.wake {
				waitFor(t, &stderr, "a wake signal for the new mail", func(log string) bool {
					return strings.Count(log, `msg="wake signal sent"`) >= 2
				})
			}

			cancel()
			select {
			case code := <-exit:
				if code != 0 {
					t.Errorf("exit code %d after a clean stop, want 0", code)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the program did not stop")
			}

			// Starting up brings no notification, so the one for the message
			// is the only one.
			if got := notifications(t, endpoint); len(got) != 1 || got[0] != tt.want {
				t.Errorf("got notifications %+v, want only %+v", got, tt.want)
			}
			for _, req := range endpoint.Requests() {
				switch auth := req.Header.Get("Authorization"); {
				case req.Path != "/" && auth != "":
					t.Errorf("the token for notifications was sent with a wake signal")
				case req.Path == "/" && tt.token && auth != "Bearer "+notifyToken:
					t.Errorf("got Authorization %q with a notification, want the token", auth)
				case req.Path == "/" && !tt.token && auth != "":
					t.Errorf("got Authorization %q with a notification, want none", auth)
				}
			}
			if got := srv.DetailRequests() > 0; got != tt.reads {
				t.Errorf("the mail server was asked about messages: %v, want %v", got, tt.reads)
			}

			log := stderr.String()
			for _, want := range []string{
				fmt.Sprintf(`msg="new mail" account=test folder=INBOX count=1 first_uid=%d last_uid=%d`, uid, uid),
				`msg="notifications on" account=test content=` + level,
				`msg="notification sent" account=test messages=1`,
				"msg=stopped",
			} {
				if !strings.Contains(log, want) {
					t.Errorf("the log does not contain %s:\n%s", want, log)
				}
			}
			for _, private := range []string{
				imaptest.Password, imaptest.Username, "S3cret", notifyTopic, notifyToken, "upS3cretTopicName",
				"Alice", "alice", "Lunch", "Friday", "See you there",
			} {
				if strings.Contains(log, private) {
					t.Errorf("the log contains %q", private)
				}
			}
		})
	}
}

func waitFor(t *testing.T, stderr *lockedBuffer, what string, cond func(log string) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond(stderr.String()) {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s; output so far:\n%s", what, stderr)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRunRejects(t *testing.T) {
	const account = `
[[account]]
name = "test"
imap = "imap.example.org:993"
username = "user@example.org"
`
	missing := filepath.Join(t.TempDir(), "missing")

	tests := []struct {
		name     string
		args     []string
		wantCode int
		wantText string
	}{
		{"unknown flag", []string{"-verbose"}, 2, "flag provided but not defined"},
		{"stray argument", []string{"start"}, 2, `unexpected argument "start"`},
		{"unknown log level", []string{"-log-level", "loud"}, 2, `unknown log level "loud"`},
		{"missing configuration", []string{"-config", missing}, 1, missing},
		{"invalid configuration", []string{"-config", writeFile(t, "c.toml", account)}, 1, "one of password_file or password_env is required"},
		{"several problems", []string{"-config", writeFile(t, "c.toml", "[[account]]\n")}, 1, "4 problems:"},
		{"unreadable password", []string{"-config", writeFile(t, "c.toml", account+fmt.Sprintf("password_file = %q\n", missing))}, 1, `account "test"`},
		{"unreadable wake address", []string{"-config", wakeConfig(t, account, "ntfy.example.org", "")}, 1, "wake address: open"},
		{"wake address on a host that is not allowed", []string{"-config", wakeConfig(t, account, "other.example.org", "https://ntfy.example.org/upS3cret")}, 1, `add "ntfy.example.org" to allowed_hosts under [push]`},
		{"wake address without TLS", []string{"-config", wakeConfig(t, account, "ntfy.example.org", "http://ntfy.example.org/upS3cret")}, 1, "wake address: it must start with https://"},
		{"wake address that is not one", []string{"-config", wakeConfig(t, account, "ntfy.example.org", "upS3cret")}, 1, "wake address: it must start with https://"},
		{"unreadable notification address", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "", "-")}, 1, "reading the notification address: open"},
		{"notification address on a host that is not allowed", []string{"-config", notifyConfig(t, account, "other.example.org", "https://ntfy.example.org/mail-S3cret", "-")}, 1, `add "ntfy.example.org" to allowed_hosts under [push]`},
		{"notification address on a port that is not allowed", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "https://ntfy.example.org:8443/mail-S3cret", "-")}, 1, `add "ntfy.example.org:8443" to allowed_hosts under [push]`},
		{"notification address without TLS", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "http://ntfy.example.org/mail-S3cret", "-")}, 1, "the notification address cannot be used: it must start with https://"},
		{"notification address without a topic", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "https://ntfy.example.org/", "-")}, 1, "the notification address cannot be used: it must end with the name of a topic"},
		{"a wake address where notifications should go", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "https://ntfy.example.org/upS3cretTopic1?up=1", "-")}, 1, "the notification address cannot be used: it must end with the name of the topic, with no ? or # after it"},
		{"unreadable notification token", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "https://ntfy.example.org/mail-S3cret", "")}, 1, "reading the notification token: open"},
		{"notification token that is not one", []string{"-config", notifyConfig(t, account, "ntfy.example.org", "https://ntfy.example.org/mail-S3cret", "tk_S3cret with spaces")}, 1, "the notification token cannot be used: it must be a single word"},
		{"unknown content level", []string{"-config", writeFile(t, "c.toml", account+"password_env = \"P\"\n[account.notify]\nurl_env = \"U\"\ncontent = \"all\"\n")}, 1, `notify: content: it must be "none", "sender" or "sender+subject"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := run(context.Background(), tt.args, io.Discard, &stderr)
			if code != tt.wantCode {
				t.Errorf("exit code %d, want %d", code, tt.wantCode)
			}
			if !strings.Contains(stderr.String(), tt.wantText) {
				t.Errorf("output does not mention %q:\n%s", tt.wantText, &stderr)
			}
			if strings.Contains(stderr.String(), "S3cret") {
				t.Errorf("output gives away an address or a token:\n%s", &stderr)
			}
		})
	}
}

// wakeConfig writes a configuration with wake signals switched on. The wake
// address file holds address, or does not exist if address is empty.
func wakeConfig(t *testing.T, account, allowedHost, address string) string {
	t.Helper()
	urlFile := filepath.Join(t.TempDir(), "missing")
	if address != "" {
		urlFile = writeFile(t, "wake-url", address+"\n")
	}
	return writeFile(t, "c.toml", fmt.Sprintf("[push]\nallowed_hosts = [%q]\n%spassword_file = %q\n[account.wake]\nurl_file = %q\n",
		allowedHost, account, writeFile(t, "password", "secret\n"), urlFile))
}

// notifyConfig writes a configuration with notifications switched on. The
// address file holds address, or does not exist if address is empty. The
// same goes for the token, and "-" stands for a configuration without one.
func notifyConfig(t *testing.T, account, allowedHost, address, token string) string {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing")
	urlFile := missing
	if address != "" {
		urlFile = writeFile(t, "ntfy-url", address+"\n")
	}
	config := fmt.Sprintf("[push]\nallowed_hosts = [%q]\n%spassword_file = %q\n[account.notify]\nurl_file = %q\n",
		allowedHost, account, writeFile(t, "password", "secret\n"), urlFile)
	switch token {
	case "-":
	case "":
		config += fmt.Sprintf("token_file = %q\n", missing)
	default:
		config += fmt.Sprintf("token_file = %q\n", writeFile(t, "ntfy-token", token+"\n"))
	}
	return writeFile(t, "c.toml", config)
}

func TestRunVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"-version"}, &stdout, &stderr); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if !strings.HasPrefix(stdout.String(), "kittiwake ") || stderr.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", &stdout, &stderr)
	}
}
