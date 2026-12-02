package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/imaptest"
	"github.com/gureetk/kittiwake/internal/pushtest"
	"github.com/gureetk/kittiwake/internal/smtptest"
	"github.com/gureetk/kittiwake/internal/webpush"
)

// jmapConfig writes a configuration with JMAP mode for one account. extra
// goes before the rest.
func jmapConfig(t *testing.T, srv *imaptest.Server, extra ...string) (path, dir string) {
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
	config := strings.Join(extra, "\n") + fmt.Sprintf(`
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
	smtp := smtptest.New(t, smtptest.Options{Username: imaptest.Username, Password: imaptest.Password})
	trust := srv.TLSConfig()
	trust.RootCAs.AddCert(smtp.Certificate())
	testOnly.tlsConfig = trust
	t.Cleanup(func() { testOnly.tlsConfig = nil })
	config, _ := jmapConfig(t, srv)
	text, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	text = bytes.Replace(text, []byte("\n  [account.jmap]\n"),
		[]byte(fmt.Sprintf("smtp = %q\nsmtp_tls = \"starttls\"\n\n  [account.jmap]\n", smtp.Addr)), 1)
	if err := os.WriteFile(config, text, 0o600); err != nil {
		t.Fatal(err)
	}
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
			`{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:ietf:params:jmap:submission"],"methodCalls":`+calls+`}`))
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

	// A change made through JMAP reaches the mail server.
	ids := api(`[["Email/query",{"accountId":"` + account + `","filter":{"hasKeyword":"$flagged"}},"q"]]`)["methodResponses"].([]any)[0].([]any)[1].(map[string]any)["ids"].([]any)
	set := api(`[["Email/set",{"accountId":"` + account + `","update":{"` + ids[0].(string) + `":{"keywords/$seen":true,"keywords/$flagged":null}}},"s"]]`)
	if b, _ := json.Marshal(set["methodResponses"]); !strings.Contains(string(b), `"updated":{"`+ids[0].(string)+`":null}`) {
		t.Fatalf("Email/set: %s", b)
	}
	reader, err := imapread.New(imapread.Options{Addr: srv.Addr(), Username: imaptest.Username,
		Password: func() (string, error) { return imaptest.Password, nil }, TLSConfig: srv.TLSConfig()})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	contents, err := reader.Contents(context.Background(), "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if flags := strings.Join(contents.Flags[second], " "); flags != `\Seen` {
		t.Errorf("the message's flags on the server: %q", flags)
	}
	made := api(`[["Mailbox/set",{"accountId":"` + account + `","create":{"k1":{"name":"Receipts"}}},"m"]]`)
	if b, _ := json.Marshal(made["methodResponses"]); !strings.Contains(string(b), `"created":{"k1":{`) {
		t.Fatalf("Mailbox/set: %s", b)
	}
	folders, err := reader.Folders(context.Background())
	if err != nil || !slices.ContainsFunc(folders, func(f imapread.Folder) bool { return f.Name == "Receipts" }) {
		t.Errorf("the server's folders: %v, %v", folders, err)
	}

	// The configuration's address, the username by default, is the
	// account's identity.
	identities := api(`[["Identity/get",{"accountId":"` + account + `","properties":["email","name","mayDelete"]},"i"]]`)
	if b, _ := json.Marshal(identities["methodResponses"]); !strings.Contains(string(b), `"email":"`+imaptest.Username+`","id":`) ||
		!strings.Contains(string(b), `"mayDelete":false,"name":"Test User"`) {
		t.Errorf("Identity/get: %s", b)
	}

	// A message written in the app is saved, sent through the provider's
	// submission server, and filed in Sent.
	identity := identities["methodResponses"].([]any)[0].([]any)[1].(map[string]any)["list"].([]any)[0].(map[string]any)["id"].(string)
	boxes := api(`[["Mailbox/get",{"accountId":"` + account + `","properties":["name"]},"b"]]`)
	byName := map[string]string{}
	for _, b := range boxes["methodResponses"].([]any)[0].([]any)[1].(map[string]any)["list"].([]any) {
		byName[b.(map[string]any)["name"].(string)] = b.(map[string]any)["id"].(string)
	}
	drafts, inbox := byName["Receipts"], byName["INBOX"]
	if drafts == "" || inbox == "" {
		t.Fatalf("mailboxes %v", byName)
	}
	sent := api(`[["Email/set",{"accountId":"` + account + `","create":{"d":{"mailboxIds":{"` + drafts + `":true},"keywords":{"$draft":true},` +
		`"from":[{"email":"` + imaptest.Username + `"}],"to":[{"email":"carol@example.net"}],"subject":"Sent from the app",` +
		`"textBody":[{"partId":"t","type":"text/plain"}],"bodyValues":{"t":{"value":"Hello."}}}}},"e"],` +
		`["EmailSubmission/set",{"accountId":"` + account + `","create":{"s":{"identityId":"` + identity + `","emailId":"#d"}},` +
		`"onSuccessUpdateEmail":{"#s":{"mailboxIds/` + drafts + `":null,"mailboxIds/` + inbox + `":true,"keywords/$draft":null}}},"s"]]`)
	if b, _ := json.Marshal(sent["methodResponses"]); !strings.Contains(string(b), `"created":{"s":{`) || strings.Count(string(b), `"Email/set"`) != 2 {
		t.Fatalf("sending: %s", b)
	}
	if msgs := smtp.Messages(); len(msgs) != 1 || msgs[0].From != imaptest.Username || len(msgs[0].To) != 1 || msgs[0].To[0] != "carol@example.net" {
		t.Errorf("the submission server got %v", msgs)
	}
	if subject, _ := smtptest.Header(smtp.Messages()[0].Data, "Subject"); subject != "Sent from the app" {
		t.Errorf("subject %q", subject)
	}
	// Filed away: without UIDPLUS the copy it was moved from stays, marked
	// deleted.
	if contents, err := reader.Contents(context.Background(), "Receipts"); err != nil {
		t.Error(err)
	} else {
		for uid, flags := range contents.Flags {
			if !slices.Contains(flags, `\Deleted`) {
				t.Errorf("message %d is still where the draft was saved, with %q", uid, flags)
			}
		}
	}

	cancel()
	if code := <-exit; code != 0 {
		t.Fatalf("exit %d", code)
	}
	log := stderr.String()
	for _, private := range []string{password, imaptest.Password, "Hello there", "Second one", "alice@", "carol@", "Sent from the app"} {
		if strings.Contains(log, private) {
			t.Errorf("the log holds %q", private)
		}
	}
	if !strings.Contains(log, `msg=stopped`) {
		t.Error("no clean stop")
	}
	if !strings.Contains(log, `msg="message sent"`) {
		t.Error("sending was not logged")
	}
}

// pushSecret is the part of a push address that must stay out of the logs.
const pushSecret = "/upJmapS3cretTopic?up=1"

// The whole program as a mail app on a phone uses it for push: subscribe
// with keys for the Email type, read the verification from the push server
// and send the code back, then hear of new mail, encrypted, and fetch what
// changed. And the event source, for an app that keeps a connection open.
func TestJMAPPush(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.DeliverMessage("INBOX", "From: Alice <alice@example.org>\r\nSubject: Hello there\r\nMessage-ID: <1@example.org>\r\n\r\nHi.\r\n")
	endpoint := pushtest.NewEndpoint(t)
	trust := srv.TLSConfig()
	trust.RootCAs.AddCert(endpoint.Certificate())
	testOnly.tlsConfig = trust
	testOnly.pushMerge = 50 * time.Millisecond
	t.Cleanup(func() {
		testOnly.tlsConfig = nil
		testOnly.pushMerge = 0
	})
	config, _ := jmapConfig(t, srv, fmt.Sprintf("[push]\nallowed_hosts = [%q]\n", endpoint.Host()))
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
	waitFor(t, &stderr, "the first sweep", func(log string) bool { return strings.Contains(log, `msg="index ready"`) })

	api := func(calls string) []any {
		t.Helper()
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
		resp, _ := out["methodResponses"].([]any)
		if len(resp) == 0 {
			t.Fatalf("no responses: %v", out)
		}
		return resp[0].([]any)
	}
	account := ""
	req, _ := http.NewRequest("GET", "http://"+addr+"/.well-known/jmap", nil)
	req.SetBasicAuth(imaptest.Username, password)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var session map[string]any
	json.NewDecoder(res.Body).Decode(&session)
	res.Body.Close()
	for id := range session["accounts"].(map[string]any) {
		account = id
	}
	emailState := func() string {
		r := api(`[["Email/get",{"accountId":"` + account + `","ids":[]},"g"]]`)
		return r[1].(map[string]any)["state"].(string)
	}

	// The phone's keys, sent padded, as some apps do.
	device, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	r := api(`[["PushSubscription/set",{"create":{"s1":{"deviceClientId":"phone-app","url":"` + endpoint.Address(pushSecret) +
		`","types":["Email"],"keys":{"p256dh":"` + base64.URLEncoding.EncodeToString(device.PublicKey().Bytes()) +
		`","auth":"` + base64.URLEncoding.EncodeToString(auth) + `"}}}},"c"]]`)
	created, _ := r[1].(map[string]any)["created"].(map[string]any)
	if created["s1"] == nil {
		t.Fatalf("not subscribed: %v", r)
	}
	id := created["s1"].(map[string]any)["id"].(string)

	read := func(n int) map[string]any {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for len(endpoint.Requests()) < n {
			if time.Now().After(deadline) {
				t.Fatalf("push message %d did not arrive; log:\n%s", n, stderr.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
		got := endpoint.Requests()[n-1]
		if got.Header.Get("Content-Encoding") != "aes128gcm" || got.Header.Get("TTL") == "" {
			t.Errorf("push message %d headers %v", n, got.Header)
		}
		plain, err := webpush.Decrypt(device, auth, []byte(got.Body))
		if err != nil {
			t.Fatalf("push message %d: %v", n, err)
		}
		var msg map[string]any
		if err := json.Unmarshal(plain, &msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	verification := read(1)
	if verification["@type"] != "PushVerification" || verification["pushSubscriptionId"] != id {
		t.Fatalf("verification %v", verification)
	}
	r = api(`[["PushSubscription/set",{"update":{"` + id + `":{"verificationCode":"` + verification["verificationCode"].(string) + `"}}},"c"]]`)
	if updated, _ := r[1].(map[string]any)["updated"].(map[string]any); updated == nil {
		t.Fatalf("verification refused: %v", r)
	}

	// The event source, open until the first change.
	events, err := http.NewRequest("GET", "http://"+addr+"/jmap/eventsource?types=Email&closeafter=state&ping=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	events.SetBasicAuth(imaptest.Username, password)
	stream, err := http.DefaultClient.Do(events)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	streamed := make(chan string, 1)
	go func() {
		body, _ := io.ReadAll(bufio.NewReader(stream.Body))
		streamed <- string(body)
	}()

	before := emailState()
	srv.DeliverMessage("INBOX", "From: Bob <bob@example.org>\r\nSubject: Second one\r\nMessage-ID: <2@example.org>\r\n\r\nHi.\r\n")
	change := read(2)
	changed, _ := change["changed"].(map[string]any)[account].(map[string]any)
	if change["@type"] != "StateChange" || len(changed) != 1 || changed["Email"] == nil || changed["Email"] == before {
		t.Fatalf("state change %v", change)
	}
	r = api(`[["Email/changes",{"accountId":"` + account + `","sinceState":"` + before + `"},"c"]]`)
	if got := r[1].(map[string]any); len(got["created"].([]any)) != 1 || got["newState"] != changed["Email"] {
		t.Errorf("Email/changes after the push: %v", got)
	}

	select {
	case body := <-streamed:
		if !strings.Contains(body, "event: state") || !strings.Contains(body, changed["Email"].(string)) {
			t.Errorf("event stream %q", body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event stream did not end after its state event")
	}

	cancel()
	if code := <-exit; code != 0 {
		t.Fatalf("exit %d", code)
	}
	log := stderr.String()
	for _, private := range []string{password, imaptest.Password, "upJmapS3cretTopic", verification["verificationCode"].(string), "Second one"} {
		if strings.Contains(log, private) {
			t.Errorf("the log holds %q", private)
		}
	}
}

// What an app asks for is not read over the connection the index is kept
// in step over: an app that takes its time, over a download say, holds the
// connection it reads over for as long, and must not hold up the syncing.
func TestAppsDoNotReadOverTheSyncersConnection(t *testing.T) {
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
	// From here until new mail comes, or a minute has gone, nothing is
	// synced, and the connection it was done over is kept, unused.
	waitFor(t, &stderr, "the first sweep", func(log string) bool { return strings.Contains(log, `msg="index brought up to date"`) })
	before := srv.Connections()

	do := func(method, path, body string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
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
	var account string
	for id := range do("GET", "/.well-known/jmap", "")["accounts"].(map[string]any) {
		account = id
	}
	// The text of a message is not in the index: it is read from the mail
	// server when an app asks for it.
	out := do("POST", "/jmap/api", `{"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],"methodCalls":[
		["Email/query",{"accountId":"`+account+`"},"q"],
		["Email/get",{"accountId":"`+account+`","#ids":{"resultOf":"q","name":"Email/query","path":"/ids"},"properties":["bodyValues"],"fetchAllBodyValues":true},"g"]]}`)
	if b, _ := json.Marshal(out["methodResponses"]); !strings.Contains(string(b), `"value":"Hi.`) {
		t.Fatalf("Email/get: %s", b)
	}
	if got := srv.Connections() - before; got != 1 {
		t.Errorf("reading for an app opened %d connections to the mail server, want 1 of its own", got)
	}

	cancel()
	select {
	case <-exit:
	case <-time.After(10 * time.Second):
		t.Fatal("the program did not stop")
	}
}

// A message that is on its way to the mail server when the program is told
// to stop is seen through: the program stays until it has gone and is on
// record, where it would otherwise close the index under it and leave the
// app to find its draft unsent.
func TestStoppingLetsASendFinish(t *testing.T) {
	srv := imaptest.NewServer(t)
	srv.DeliverMessage("INBOX", "From: "+imaptest.Username+"\r\nTo: carol@example.net\r\nSubject: On its way\r\nMessage-ID: <1@example.org>\r\n\r\nHi.\r\n")
	smtp := smtptest.New(t, smtptest.Options{Username: imaptest.Username, Password: imaptest.Password})
	trust := srv.TLSConfig()
	trust.RootCAs.AddCert(smtp.Certificate())
	testOnly.tlsConfig = trust
	t.Cleanup(func() { testOnly.tlsConfig = nil })
	config, _ := jmapConfig(t, srv)
	text, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	text = bytes.Replace(text, []byte("\n  [account.jmap]\n"),
		[]byte(fmt.Sprintf("smtp = %q\nsmtp_tls = \"starttls\"\n\n  [account.jmap]\n", smtp.Addr)), 1)
	if err := os.WriteFile(config, text, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := runCommand(t, "-config", config, "key", "generate"); code != 0 {
		t.Fatal(errs)
	}
	_, password, _ := runCommand(t, "-config", config, "device", "add", "test", "phone")
	password = strings.TrimSpace(password)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr lockedBuffer
	exit := make(chan int, 1)
	go func() { exit <- run(ctx, []string{"-config", config}, io.Discard, &stderr) }()
	var addr string
	waitFor(t, &stderr, "the JMAP server to start", func(log string) bool {
		m := regexp.MustCompile(`msg="jmap on" listen=(\S+)`).FindStringSubmatch(log)
		if m != nil {
			addr = m[1]
		}
		return m != nil
	})
	waitFor(t, &stderr, "the index", func(log string) bool { return strings.Contains(log, `msg="index ready"`) })

	const using = `"using":["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail","urn:ietf:params:jmap:submission"]`
	do := func(method, path, body string) []byte {
		req, _ := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
		req.SetBasicAuth(imaptest.Username, password)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil // the program is stopping
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return b
	}
	var session struct {
		Accounts map[string]any `json:"accounts"`
	}
	json.Unmarshal(do("GET", "/.well-known/jmap", ""), &session)
	var account string
	for id := range session.Accounts {
		account = id
	}
	found := do("POST", "/jmap/api", `{`+using+`,"methodCalls":[
		["Email/query",{"accountId":"`+account+`"},"q"],["Identity/get",{"accountId":"`+account+`"},"i"]]}`)
	ids := regexp.MustCompile(`"ids":\["([^"]+)"\].*"id":"([^"]+)"`).FindSubmatch(found)
	if ids == nil {
		t.Fatalf("no message or no identity: %s", found)
	}

	release := smtp.HoldData()
	defer release()
	go do("POST", "/jmap/api", `{`+using+`,"methodCalls":[["EmailSubmission/set",{"accountId":"`+account+`",
		"create":{"s":{"emailId":"`+string(ids[1])+`","identityId":"`+string(ids[2])+`"}}},"s"]]}`)
	deadline := time.Now().Add(10 * time.Second)
	for !slices.Contains(smtp.Commands(), "DATA") {
		if time.Now().After(deadline) {
			t.Fatalf("the message never set off; log:\n%s", &stderr)
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case <-exit:
		t.Fatalf("the program stopped with a message on its way; log:\n%s", &stderr)
	case <-time.After(4 * time.Second): // requests get three seconds to end
	}
	release()
	select {
	case <-exit:
	case <-time.After(10 * time.Second):
		t.Fatal("the program did not stop")
	}
	if log := stderr.String(); !strings.Contains(log, `msg="message sent"`) || strings.Contains(log, "could not record") {
		t.Errorf("the message was not seen through:\n%s", log)
	}
}
