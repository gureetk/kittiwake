package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imaptest"
)

// jmapConfig writes a configuration with JMAP mode for one account.
func jmapConfig(t *testing.T, srv *imaptest.Server) (path, dir string) {
	t.Helper()
	dir = t.TempDir()
	password := filepath.Join(dir, "password")
	if err := os.WriteFile(password, []byte(imaptest.Password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A free port, found by asking for any and letting it go again.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := ln.Addr().String()
	ln.Close()
	path = filepath.Join(dir, "kittiwake.toml")
	config := fmt.Sprintf(`
[jmap]
listen = %q
public_url = "https://mail.example.org"
index = "index.db"
index_key_file = "index.key"

[[account]]
name = "test"
imap = %q
username = %q
password_file = %q

  [account.jmap]
  name = "Test User"
`, listen, srv.Addr(), imaptest.Username, password)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, dir
}

// runCommand runs the program to completion and returns its exit code and
// output.
func runCommand(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestJMAPCommands(t *testing.T) {
	srv := imaptest.NewServer(t)
	config, dir := jmapConfig(t, srv)

	if code, out, _ := runCommand(t, "-config", config, "key", "generate"); code != 0 || !strings.Contains(out, "index.key") {
		t.Fatalf("key generate: %d %q", code, out)
	}
	if info, err := os.Stat(filepath.Join(dir, "index.key")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", info, err)
	}
	if code, _, errs := runCommand(t, "-config", config, "key", "generate"); code != 1 || !strings.Contains(errs, "exists") {
		t.Errorf("a second key: %d %q", code, errs)
	}

	code, password, _ := runCommand(t, "-config", config, "device", "add", "test", "phone")
	password = strings.TrimSpace(password)
	if code != 0 || !regexp.MustCompile(`^[a-z2-7]{4}(-[a-z2-7]{4}){5}$`).MatchString(password) {
		t.Fatalf("device add: %d %q", code, password)
	}
	if code, out, _ := runCommand(t, "-config", config, "device", "list", "test"); code != 0 || !strings.Contains(out, "phone") || !strings.Contains(out, "never") {
		t.Errorf("device list: %d %q", code, out)
	}
	if code, out, _ := runCommand(t, "-config", config, "device", "list", "test"); strings.Contains(out, password) || code != 0 {
		t.Error("device list shows the password")
	}
	if code, out, _ := runCommand(t, "-config", config, "device", "remove", "test", "phone"); code != 0 || !strings.Contains(out, "removed") {
		t.Errorf("device remove: %d %q", code, out)
	}
	for _, args := range [][]string{
		{"device", "add", "nobody", "phone"},
		{"device", "remove", "test", "phone"},
	} {
		if code, _, _ := runCommand(t, append([]string{"-config", config}, args...)...); code != 1 {
			t.Errorf("%v: exit %d, want 1", args, code)
		}
	}
	for _, args := range [][]string{{"device"}, {"device", "add", "test"}, {"key"}, {"key", "rotate"}, {"other"}} {
		if code, _, _ := runCommand(t, append([]string{"-config", config}, args...)...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}

	// A wrong key is refused at start-up, with advice.
	if err := os.WriteFile(filepath.Join(dir, "index.key"), []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCommand(t, "-config", config); code != 1 || !strings.Contains(errs, "key generate") {
		t.Errorf("start with a bad key: %d %q", code, errs)
	}
}

// The whole program in JMAP mode: a device signs in, reads the mailbox,
// and sees new mail once the watcher has noticed it.
func TestJMAPMode(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.DeliverMessage("INBOX", "From: Alice <alice@example.org>\r\nSubject: Hello there\r\nMessage-ID: <1@example.org>\r\n\r\nHi.\r\n")
	testOnly.tlsConfig = srv.TLSConfig()
	t.Cleanup(func() { testOnly.tlsConfig = nil })
	config, _ := jmapConfig(t, srv)
	if code, _, errs := runCommand(t, "-config", config, "key", "generate"); code != 0 {
		t.Fatal(errs)
	}
	_, password, _ := runCommand(t, "-config", config, "device", "add", "test", "phone")
	password = strings.TrimSpace(password)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr lockedBuffer
	exit := make(chan int, 1)
	go func() { exit <- run(ctx, []string{"-config", config, "-log-level", "debug"}, io.Discard, &stderr) }()

	var addr string
	waitFor(t, &stderr, "the JMAP server to start", func(log string) bool {
		m := regexp.MustCompile(`msg="jmap on" listen=(\S+)`).FindStringSubmatch(log)
		if m != nil {
			addr = m[1]
		}
		return m != nil
	})
	api := func(calls string) map[string]any {
		req, _ := http.NewRequest("POST", "http://"+addr+"/jmap/api", strings.NewReader(
			`{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":`+calls+`}`))
		req.SetBasicAuth(imaptest.Username, password)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		json.NewDecoder(res.Body).Decode(&out)
		return out
	}

	req, _ := http.NewRequest("GET", "http://"+addr+"/.well-known/jmap", nil)
	req.SetBasicAuth(imaptest.Username, password)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var session map[string]any
	json.NewDecoder(res.Body).Decode(&session)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || session["apiUrl"] != "https://mail.example.org/jmap/api" {
		t.Fatalf("session: %d %v", res.StatusCode, session)
	}
	var account string
	for id := range session["accounts"].(map[string]any) {
		account = id
	}

	subjects := func() string {
		out := api(`[["Email/query",{"accountId":"` + account + `"},"q"],
			["Email/get",{"accountId":"` + account + `","#ids":{"resultOf":"q","name":"Email/query","path":"/ids"},"properties":["subject"]},"g"]]`)
		b, _ := json.Marshal(out["methodResponses"])
		return string(b)
	}
	waitFor(t, &stderr, "the first message to be indexed", func(string) bool { return strings.Contains(subjects(), "Hello there") })

	second := srv.DeliverMessage("INBOX", "From: Bob <bob@example.org>\r\nSubject: Second one\r\nMessage-ID: <2@example.org>\r\n\r\nHi.\r\n")
	waitFor(t, &stderr, "new mail to reach the index", func(string) bool { return strings.Contains(subjects(), "Second one") })

	// A flag set elsewhere does not show in the folder's status, so only
	// the watcher hearing of it brings it in before the next full sweep,
	// which is a quarter of an hour away.
	srv.SetFlags("INBOX", second, imap.FlagFlagged)
	waitFor(t, &stderr, "a flag change to reach the index", func(string) bool {
		out := api(`[["Email/query",{"accountId":"` + account + `","filter":{"hasKeyword":"$flagged"}},"q"]]`)
		r, _ := out["methodResponses"].([]any)
		if len(r) != 1 || r[0].([]any)[0] != "Email/query" {
			return false
		}
		ids, _ := r[0].([]any)[1].(map[string]any)["ids"].([]any)
		return len(ids) == 1
	})

	cancel()
	if code := <-exit; code != 0 {
		t.Fatalf("exit %d", code)
	}
	log := stderr.String()
	for _, private := range []string{password, imaptest.Password, "Hello there", "Second one", "alice@"} {
		if strings.Contains(log, private) {
			t.Errorf("the log holds %q", private)
		}
	}
	if !strings.Contains(log, `msg=stopped`) {
		t.Error("no clean stop")
	}
}
