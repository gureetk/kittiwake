// Package jmapmail serves a mailbox over JMAP (RFC 8621): the methods for
// mailboxes, messages, threads and identities, and downloads of messages
// and their attachments. It reads what it can from the index and fetches
// the rest, such as the text of a message, from the mail server.
//
// Changes go through Email/set, which turns them into IMAP commands, and
// into the index at once.
package jmapmail

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/smtpsend"
	"github.com/gureetk/kittiwake/internal/store"
)

// CapSubmission is the capability identities and sending belong to.
const CapSubmission = "urn:ietf:params:jmap:submission"

// Source is what the methods need to serve one account.
type Source struct {
	Index  *store.Account
	Reader *imapread.Reader

	// Writer changes the mailbox. Without it the account is read-only.
	Writer *imapread.Writer

	// Changed is called with a folder that has changed on the server in
	// a way the index could not be told of at once, as after a move on a
	// server that does not say where messages went. It should sync the
	// folder soon. It may be nil.
	Changed func(folder string)

	// SyncFolders brings folders up to date in the index now, and returns
	// once it has them, as after a message has been added to one. Importing
	// needs it.
	SyncFolders func(ctx context.Context, folders ...string) error

	// ChangeFolders runs change, which changes folders on the server and
	// then in the index, in turn with the syncs of the index, so that
	// none of them writes a folder list read before the change. change is
	// given a function to use in place of SyncFolders, which would wait
	// for it. Mailbox/set needs it.
	ChangeFolders func(ctx context.Context, change func(sync func(ctx context.Context, folders ...string) error) error) error

	// Stale is called when the mail server and the index disagree, as when
	// a message the index has is no longer on the server. It should bring
	// the index up to date soon. It may be nil.
	Stale func()

	// Addresses lists the addresses the account may send from, as the
	// configuration gives them. An entry of "*", "@" and a domain allows
	// every address in that domain.
	Addresses []string

	// Sender hands messages to the mail provider. Without it the account
	// cannot send.
	Sender Sender

	// Logger records messages sent, by id and number of recipients. It may
	// be nil.
	Logger *slog.Logger

	// Quotas reads the mail server's quotas. It may be nil, and then the
	// account has none.
	Quotas func(ctx context.Context) ([]imapread.Quota, error)

	// sending is held by the EmailSubmission/set at work, of which there
	// is one at a time; finished has later ones refused.
	sending  sync.Mutex
	finished bool
}

// Finish waits for an EmailSubmission/set that is at work to end, and has
// every later one refused. It is for stopping: a message that is being
// sent when the program is told to stop has gone, or soon will have, and
// if the index closed before that was on record and the message filed as
// the client asked, the client would find its draft where it left it and
// send it again.
func (s *Source) Finish() {
	s.sending.Lock()
	s.finished = true
	s.sending.Unlock()
}

// Sender hands messages to the mail provider for sending;
// *smtpsend.Sender is one.
type Sender interface {
	Send(ctx context.Context, env smtpsend.Envelope, msg []byte) (*smtpsend.Sent, error)
}

// Register adds the mail methods and downloads to a server. Each account
// served needs a *Source as its Data and AccountCapabilities as its
// capabilities.
func Register(s *jmap.Server) {
	s.SetCapability(jmap.CapMail, map[string]any{})
	s.SetCapability(CapSubmission, map[string]any{})
	s.SetCapability(CapQuota, map[string]any{})
	limits := s.Limits()
	s.Register("Mailbox/get", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return mailboxGet(ctx, c, limits) })
	s.Register("Email/query", jmap.CapMail, emailQuery)
	s.Register("Email/get", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return emailGet(ctx, c, limits) })
	s.Register("Thread/get", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return threadGet(ctx, c, limits) })
	s.Register("Identity/get", CapSubmission, func(ctx context.Context, c *jmap.Call) (any, error) { return identityGet(ctx, c, limits) })
	s.Register("Identity/changes", CapSubmission, changes(store.TypeIdentity, false))
	s.Register("Identity/set", CapSubmission, func(ctx context.Context, c *jmap.Call) (any, error) { return identitySet(ctx, c, limits) })
	s.Register("EmailSubmission/get", CapSubmission, func(ctx context.Context, c *jmap.Call) (any, error) { return emailSubmissionGet(ctx, c, limits) })
	s.Register("EmailSubmission/changes", CapSubmission, changes(store.TypeEmailSubmission, false))
	s.Register("EmailSubmission/query", CapSubmission, emailSubmissionQuery)
	s.Register("EmailSubmission/queryChanges", CapSubmission, emailSubmissionQueryChanges)
	s.Register("EmailSubmission/set", CapSubmission, func(ctx context.Context, c *jmap.Call) (any, error) { return emailSubmissionSet(ctx, c, limits) })
	s.Register("Mailbox/changes", jmap.CapMail, changes(store.TypeMailbox, true))
	s.Register("Email/changes", jmap.CapMail, changes(store.TypeEmail, false))
	s.Register("Thread/changes", jmap.CapMail, changes(store.TypeThread, false))
	s.Register("Email/queryChanges", jmap.CapMail, emailQueryChanges)
	s.Register("Quota/get", CapQuota, func(ctx context.Context, c *jmap.Call) (any, error) { return quotaGet(ctx, c, limits) })
	s.Register("Quota/changes", CapQuota, quotaChanges)
	s.Register("Quota/query", CapQuota, quotaQuery)
	s.Register("Quota/queryChanges", CapQuota, quotaQueryChanges)
	s.Register("SearchSnippet/get", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return searchSnippetGet(ctx, c, limits) })
	s.Register("Email/set", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return emailSet(ctx, c, limits) })
	s.Register("Email/import", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return emailImport(ctx, c, limits) })
	s.Register("Email/copy", jmap.CapMail, emailCopy)
	s.Register("Mailbox/query", jmap.CapMail, mailboxQuery)
	s.Register("Mailbox/queryChanges", jmap.CapMail, mailboxQueryChanges)
	s.Register("Blob/copy", jmap.CapCore, blobCopy)
	s.Register("Mailbox/set", jmap.CapMail, func(ctx context.Context, c *jmap.Call) (any, error) { return mailboxSet(ctx, c, limits) })
	s.Handle("POST /jmap/upload/{account}/", upload(limits))
	s.Handle("GET /jmap/download/{account}/{blob}/{name}", download)
}

// AccountCapabilities returns the capability objects of an account served
// by this package.
func AccountCapabilities(limits jmap.Limits) map[string]any {
	return map[string]any{
		jmap.CapMail: map[string]any{
			// IMAP keeps a message in one folder.
			"maxMailboxesPerEmail":       1,
			"maxMailboxDepth":            nil,
			"maxSizeMailboxName":         490,
			"maxSizeAttachmentsPerEmail": limits.MaxSizeUpload,
			"emailQuerySortOptions":      []string{"receivedAt", "sentAt", "size"},
			"mayCreateTopLevelMailbox":   true,
		},
		CapSubmission: map[string]any{
			"maxDelayedSend":       0,
			"submissionExtensions": map[string]any{},
		},
		CapQuota: map[string]any{},
	}
}

// source returns what serves an account.
func source(a *jmap.Account) *Source {
	s, _ := a.Data.(*Source)
	return s
}

// getArgs are the arguments every /get method takes (RFC 8620, 5.1).
type getArgs struct {
	AccountID  string    `json:"accountId"`
	IDs        *[]string `json:"ids"`
	Properties *[]string `json:"properties"`
}

// account resolves the accountId of a call.
func account(c *jmap.Call, id string) (*jmap.Account, *Source, error) {
	a, err := c.Account(id)
	if err != nil {
		return nil, nil, err
	}
	src := source(a)
	if src == nil {
		return nil, nil, &jmap.MethodError{Type: "accountNotSupportedByMethod"}
	}
	return a, src, nil
}

// properties works out which properties to return: those asked for, or
// all known ones, and always the one named by always, if any. An unknown
// property is an error.
func properties(asked *[]string, known []string, isKnown func(string) bool, always string) ([]string, error) {
	if asked == nil {
		return known, nil
	}
	// Sets, not lists, to look in: a client may ask for any number of
	// header properties.
	props := []string{}
	seen := make(map[string]bool, len(*asked)+1)
	if always != "" {
		props = append(props, always)
		seen[always] = true
	}
	isKnownName := make(map[string]bool, len(known))
	for _, k := range known {
		isKnownName[k] = true
	}
	for _, p := range *asked {
		if !isKnownName[p] && (isKnown == nil || !isKnown(p)) {
			return nil, &jmap.MethodError{Type: "invalidArguments", Description: "unknown property " + p}
		}
		if !seen[p] {
			props = append(props, p)
			seen[p] = true
		}
	}
	return props, nil
}

// pick keeps the given properties of an object.
func pick(obj map[string]any, props []string) map[string]any {
	out := make(map[string]any, len(props))
	for _, p := range props {
		if v, ok := obj[p]; ok {
			out[p] = v
		}
	}
	return out
}

// getList answers the ids of a /get (RFC 8620, 5.1) from all there is,
// each made an object by object. With no ids it lists every one, in order;
// otherwise each id asked for once, in the list if there is such an object
// and in notFound if not.
func getList[T any](ids *[]string, props []string, all []T, object func(T) map[string]any) (list []map[string]any, notFound []string) {
	list, notFound = []map[string]any{}, []string{}
	byID := make(map[string]map[string]any, len(all))
	for _, v := range all {
		obj := object(v)
		if ids == nil {
			list = append(list, pick(obj, props))
		} else if id, _ := obj["id"].(string); byID[id] == nil {
			byID[id] = obj
		}
	}
	if ids == nil {
		return list, notFound
	}
	asked := map[string]bool{}
	for _, id := range *ids {
		if asked[id] {
			continue
		}
		asked[id] = true
		if obj, ok := byID[id]; ok {
			list = append(list, pick(obj, props))
		} else {
			notFound = append(notFound, id)
		}
	}
	return list, notFound
}

// tooLarge is the error for a /get that asks for more objects than the
// server allows at once.
var tooLarge = &jmap.MethodError{Type: "requestTooLarge"}

// unavailable is the error for a call that needs the mail server when it
// cannot be reached.
var unavailable = &jmap.MethodError{Type: "serverUnavailable", Description: "the mail server could not be reached; try again later"}

// fromServer turns an error from the mail server into one for the client,
// keeping the cause for the log.
func fromServer(err error) error {
	var me *jmap.MethodError
	if errors.As(err, &me) {
		return err
	}
	return jmap.Because(unavailable, err)
}
