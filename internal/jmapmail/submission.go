package jmapmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/smtpsend"
	"github.com/gureetk/kittiwake/internal/store"
)

// maxRecipients is how many recipients one message may have.
const maxRecipients = 100

var submissionProperties = []string{"id", "identityId", "emailId", "threadId", "envelope", "sendAt",
	"undoStatus", "deliveryStatus", "dsnBlobIds", "mdnBlobIds"}

// submissionServerSet are the properties the server sets.
var submissionServerSet = []string{"id", "threadId", "sendAt", "deliveryStatus", "dsnBlobIds", "mdnBlobIds"}

func submissionObject(s store.Submission) map[string]any {
	rcpt := make([]map[string]any, len(s.RcptTo))
	for i, r := range s.RcptTo {
		rcpt[i] = map[string]any{"email": r, "parameters": nil}
	}
	var delivery any
	if s.Delivery != nil {
		delivery = s.Delivery
	}
	return map[string]any{
		"id":         s.ID,
		"identityId": s.Identity,
		"emailId":    s.Email,
		"threadId":   s.Thread,
		"envelope": map[string]any{
			"mailFrom": map[string]any{"email": s.MailFrom, "parameters": nil},
			"rcptTo":   rcpt,
		},
		"sendAt":         s.SendAt.UTC().Format(time.RFC3339),
		"undoStatus":     "final",
		"deliveryStatus": delivery,
		"dsnBlobIds":     []string{},
		"mdnBlobIds":     []string{},
	}
}

func (src *Source) log() *slog.Logger {
	if src.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return src.Logger
}

// emailSubmissionGet is EmailSubmission/get (RFC 8621, 7.1).
func emailSubmissionGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args getArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	props, err := properties(args.Properties, submissionProperties, nil, "id")
	if err != nil {
		return nil, err
	}
	if args.IDs != nil && len(*args.IDs) > limits.MaxObjectsInGet {
		return nil, tooLarge
	}
	state, err := src.Index.State(ctx, store.TypeEmailSubmission)
	if err != nil {
		return nil, err
	}
	all, err := src.Index.Submissions(ctx)
	if err != nil {
		return nil, err
	}
	list := []map[string]any{}
	notFound := []string{}
	if args.IDs == nil {
		for _, s := range all {
			list = append(list, pick(submissionObject(s), props))
		}
	} else {
		for _, want := range *args.IDs {
			i := slices.IndexFunc(all, func(s store.Submission) bool { return s.ID == want })
			switch {
			case i >= 0 && !slices.ContainsFunc(list, func(o map[string]any) bool { return o["id"] == want }):
				list = append(list, pick(submissionObject(all[i]), props))
			case i < 0 && !slices.Contains(notFound, want):
				notFound = append(notFound, want)
			}
		}
	}
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

// emailSubmissionQuery is EmailSubmission/query (RFC 8621, 7.3).
func emailSubmissionQuery(ctx context.Context, c *jmap.Call) (any, error) {
	var args queryArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if args.Limit != nil && *args.Limit < 0 {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "limit is negative"}
	}
	match, err := submissionFilter(args.Filter, 0)
	if err != nil {
		return nil, err
	}
	less, err := submissionSort(args.Sort)
	if err != nil {
		return nil, err
	}
	state, err := src.Index.State(ctx, store.TypeEmailSubmission)
	if err != nil {
		return nil, err
	}
	all, err := src.Index.Submissions(ctx)
	if err != nil {
		return nil, err
	}
	var found []store.Submission
	for _, s := range all {
		if match(s) {
			found = append(found, s)
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return less(found[i], found[j]) })
	ids := make([]string, len(found))
	for i, s := range found {
		ids[i] = s.ID
	}

	total := len(ids)
	start := args.Position
	if args.Anchor != nil {
		i := slices.Index(ids, *args.Anchor)
		if i < 0 {
			return nil, &jmap.MethodError{Type: "anchorNotFound"}
		}
		start = i + args.AnchorOffset
	} else if start < 0 {
		start += total
	}
	start = max(0, min(start, total))
	end := total
	if args.Limit != nil {
		end = min(total, start+*args.Limit)
	}
	out := map[string]any{
		"accountId":           args.AccountID,
		"queryState":          state,
		"canCalculateChanges": false,
		"position":            start,
		"ids":                 ids[start:end],
	}
	if args.CalculateTotal {
		out["total"] = total
	}
	return out, nil
}

// submissionFilter reads a FilterOperator or FilterCondition (RFC 8620,
// 5.5; RFC 8621, 7.3).
func submissionFilter(raw json.RawMessage, depth int) (func(store.Submission) bool, error) {
	if len(raw) == 0 || isNull(raw) {
		return func(store.Submission) bool { return true }, nil
	}
	if depth > 10 {
		return nil, unsupportedFilter("the filter is nested too deeply")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, &jmap.MethodError{Type: "invalidArguments", Description: "a filter is an object"}
	}
	if op, ok := fields["operator"]; ok {
		var f struct {
			Operator   string            `json:"operator"`
			Conditions []json.RawMessage `json:"conditions"`
		}
		if json.Unmarshal(op, &f.Operator) != nil || json.Unmarshal(fields["conditions"], &f.Conditions) != nil {
			return nil, &jmap.MethodError{Type: "invalidArguments", Description: "a filter operator needs operator and conditions"}
		}
		var parts []func(store.Submission) bool
		for _, cond := range f.Conditions {
			m, err := submissionFilter(cond, depth+1)
			if err != nil {
				return nil, err
			}
			parts = append(parts, m)
		}
		switch f.Operator {
		case "AND":
			return func(s store.Submission) bool {
				for _, p := range parts {
					if !p(s) {
						return false
					}
				}
				return true
			}, nil
		case "OR":
			return func(s store.Submission) bool {
				return slices.ContainsFunc(parts, func(p func(store.Submission) bool) bool { return p(s) })
			}, nil
		case "NOT":
			return func(s store.Submission) bool {
				return !slices.ContainsFunc(parts, func(p func(store.Submission) bool) bool { return p(s) })
			}, nil
		}
		return nil, unsupportedFilter("operator " + f.Operator)
	}

	var tests []func(store.Submission) bool
	idList := func(name string, get func(store.Submission) string) error {
		var ids []string
		if json.Unmarshal(fields[name], &ids) != nil {
			return &jmap.MethodError{Type: "invalidArguments", Description: name + " is a list of ids"}
		}
		tests = append(tests, func(s store.Submission) bool { return slices.Contains(ids, get(s)) })
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		var err error
		switch name {
		case "identityIds":
			err = idList(name, func(s store.Submission) string { return s.Identity })
		case "emailIds":
			err = idList(name, func(s store.Submission) string { return s.Email })
		case "threadIds":
			err = idList(name, func(s store.Submission) string { return s.Thread })
		case "undoStatus":
			var status string
			if json.Unmarshal(fields[name], &status) != nil {
				return nil, &jmap.MethodError{Type: "invalidArguments", Description: "undoStatus is a string"}
			}
			tests = append(tests, func(store.Submission) bool { return status == "final" })
		case "before", "after":
			var when time.Time
			if json.Unmarshal(fields[name], &when) != nil {
				return nil, &jmap.MethodError{Type: "invalidArguments", Description: name + " is a UTCDate"}
			}
			if name == "before" {
				tests = append(tests, func(s store.Submission) bool { return s.SendAt.Before(when) })
			} else {
				tests = append(tests, func(s store.Submission) bool { return !s.SendAt.Before(when) })
			}
		default:
			return nil, unsupportedFilter("no condition " + name)
		}
		if err != nil {
			return nil, err
		}
	}
	return func(s store.Submission) bool {
		for _, t := range tests {
			if !t(s) {
				return false
			}
		}
		return true
	}, nil
}

// submissionSort reads the sort of EmailSubmission/query: by emailId,
// threadId or sentAt, which RFC 8621 names, or sendAt, the property it
// means. Without one the order is the order of sending.
func submissionSort(sorts []sortArg) (func(a, b store.Submission) bool, error) {
	type key struct {
		cmp func(a, b store.Submission) int
		asc bool
	}
	var keys []key
	for _, s := range sorts {
		var cmp func(a, b store.Submission) int
		switch s.Property {
		case "emailId":
			cmp = func(a, b store.Submission) int { return strings.Compare(a.Email, b.Email) }
		case "threadId":
			cmp = func(a, b store.Submission) int { return strings.Compare(a.Thread, b.Thread) }
		case "sentAt", "sendAt":
			cmp = func(a, b store.Submission) int { return a.SendAt.Compare(b.SendAt) }
		default:
			return nil, &jmap.MethodError{Type: "unsupportedSort", Description: "submissions sort by emailId, threadId or sentAt"}
		}
		keys = append(keys, key{cmp: cmp, asc: s.IsAscending == nil || *s.IsAscending})
	}
	return func(a, b store.Submission) bool {
		for _, k := range keys {
			if c := k.cmp(a, b); c != 0 {
				return (c < 0) == k.asc
			}
		}
		return false
	}, nil
}

// emailSubmissionQueryChanges answers that it cannot: the results of a
// query are not kept, and EmailSubmission/query says so.
func emailSubmissionQueryChanges(_ context.Context, c *jmap.Call) (any, error) {
	var args struct {
		AccountID string `json:"accountId"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	if _, _, err := account(c, args.AccountID); err != nil {
		return nil, err
	}
	return nil, cannotCalculate
}

// emailSubmissionSet is EmailSubmission/set (RFC 8621, 7.5). Creating a
// submission sends the message over SMTP at once, so it is final from the
// start: it cannot be cancelled, and updating it can only say so.
// Destroying one forgets it and does not touch the message.
func emailSubmissionSet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args struct {
		AccountID             string                                `json:"accountId"`
		IfInState             *string                               `json:"ifInState"`
		Create                map[string]json.RawMessage            `json:"create"`
		Update                map[string]map[string]json.RawMessage `json:"update"`
		Destroy               []string                              `json:"destroy"`
		OnSuccessUpdateEmail  map[string]map[string]json.RawMessage `json:"onSuccessUpdateEmail"`
		OnSuccessDestroyEmail []string                              `json:"onSuccessDestroyEmail"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if src.Writer == nil {
		return nil, readOnly
	}
	if len(args.Create)+len(args.Update)+len(args.Destroy) > limits.MaxObjectsInSet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}
	oldState, err := src.Index.State(ctx, store.TypeEmailSubmission)
	if err != nil {
		return nil, err
	}
	if args.IfInState != nil && *args.IfInState != oldState {
		return nil, &jmap.MethodError{Type: "stateMismatch"}
	}

	// Once a message is handed to the mail server it has gone, and what
	// follows from that must follow whatever becomes of the client's
	// connection: the record of it, and what the client asked to be done
	// with the message. A phone that lost its connection at the wrong
	// moment would otherwise find its draft where it left it, and send it
	// again.
	ctx = context.WithoutCancel(ctx)

	// Read before anything is sent. Nothing after a message has gone may
	// fail the call: a client told that the call failed sends again.
	all, err := src.Index.Submissions(ctx)
	if err != nil {
		return nil, err
	}

	// succeeded maps each submission that was created, updated or
	// destroyed, by the key onSuccessUpdateEmail and onSuccessDestroyEmail
	// use for it, to its message.
	succeeded := map[string]string{}

	created := map[string]any{}
	notCreated := map[string]*setError{}
	sent := false // a message has gone out in this call
	for _, cid := range slices.Sorted(maps.Keys(args.Create)) {
		sub, serr, err := createSubmission(ctx, c, src, limits, args.Create[cid])
		if err != nil && !sent {
			return nil, fromServer(err)
		}
		if err != nil {
			src.log().Warn("a message could not be sent", "error", err)
			serr = &setError{Type: "forbiddenToSend", Description: "the mail server could not be reached; try again later"}
		}
		if serr != nil {
			notCreated[cid] = serr
			continue
		}
		sent = true
		all = append(all, *sub)
		obj := submissionObject(*sub)
		created[cid] = pick(obj, append([]string{"undoStatus"}, submissionServerSet...))
		c.Created(cid, sub.ID)
		succeeded["#"+cid] = sub.Email
	}

	find := func(raw string) (store.Submission, bool) {
		id, ok := c.ResolveID(raw)
		if !ok {
			return store.Submission{}, false
		}
		i := slices.IndexFunc(all, func(s store.Submission) bool { return s.ID == id })
		if i < 0 {
			return store.Submission{}, false
		}
		return all[i], true
	}

	updated := map[string]any{}
	notUpdated := map[string]*setError{}
	for _, raw := range slices.Sorted(maps.Keys(args.Update)) {
		sub, ok := find(raw)
		if !ok {
			notUpdated[raw] = errNotFound
			continue
		}
		if serr := checkSubmissionPatch(sub, args.Update[raw]); serr != nil {
			notUpdated[raw] = serr
			continue
		}
		updated[raw] = nil
		succeeded[raw] = sub.Email
	}

	destroyed := []string{}
	notDestroyed := map[string]*setError{}
	for _, raw := range args.Destroy {
		sub, ok := find(raw)
		if !ok {
			notDestroyed[raw] = errNotFound
			continue
		}
		err := src.Index.RemoveSubmission(ctx, sub.ID)
		switch {
		case errors.Is(err, store.ErrNoSubmission):
			notDestroyed[raw] = errNotFound
			continue
		case err != nil && !sent:
			return nil, err
		case err != nil:
			src.log().Warn("a submission could not be forgotten", "submission", sub.ID, "error", err)
			notDestroyed[raw] = &setError{Type: "serverFail", Description: "the submission could not be removed"}
			continue
		}
		destroyed = append(destroyed, sub.ID)
		succeeded[raw] = sub.Email
	}

	newState, err := src.Index.State(ctx, store.TypeEmailSubmission)
	if err != nil {
		if !sent {
			return nil, err
		}
		// The client asks for changes since the old state and finds what
		// this call made.
		src.log().Warn("the state after sending could not be read", "error", err)
		newState = oldState
	}

	// What is to happen to the messages of the submissions that succeeded
	// is one implicit Email/set, whose response follows this one.
	emailUpdates := map[string]map[string]json.RawMessage{}
	for _, key := range slices.Sorted(maps.Keys(args.OnSuccessUpdateEmail)) {
		if email, ok := succeeded[key]; ok {
			emailUpdates[email] = args.OnSuccessUpdateEmail[key]
		}
	}
	var emailDestroys []string
	for _, key := range args.OnSuccessDestroyEmail {
		if email, ok := succeeded[key]; ok && !slices.Contains(emailDestroys, email) {
			emailDestroys = append(emailDestroys, email)
		}
	}
	if len(emailUpdates) > 0 || len(emailDestroys) > 0 {
		implicit := map[string]any{"accountId": args.AccountID}
		if len(emailUpdates) > 0 {
			implicit["update"] = emailUpdates
		}
		if len(emailDestroys) > 0 {
			implicit["destroy"] = emailDestroys
		}
		sub, err := c.Implicit("Email/set", implicit)
		if err != nil {
			return nil, err
		}
		result, err := emailSet(ctx, sub, limits)
		c.Follow("Email/set", result, err)
	}

	return map[string]any{
		"accountId":    args.AccountID,
		"oldState":     oldState,
		"newState":     newState,
		"created":      nullIfEmpty(created),
		"updated":      nullIfEmpty(updated),
		"destroyed":    nullIfEmptyList(destroyed),
		"notCreated":   nullIfEmpty(notCreated),
		"notUpdated":   nullIfEmpty(notUpdated),
		"notDestroyed": nullIfEmpty(notDestroyed),
	}, nil
}

// checkSubmissionPatch checks an update to a submission. Nothing about one
// can change: undoStatus may be set to what it is, and cancelling is
// refused because the message has gone.
func checkSubmissionPatch(sub store.Submission, patch map[string]json.RawMessage) *setError {
	obj := submissionObject(sub)
	for _, prop := range slices.Sorted(maps.Keys(patch)) {
		value := patch[prop]
		if prop == "undoStatus" {
			var status string
			if json.Unmarshal(value, &status) == nil && status == "canceled" {
				return &setError{Type: "cannotUnsend", Description: "the message was handed to the mail server when it was submitted"}
			}
		}
		current, known := obj[prop]
		if !known {
			return invalidProperty(prop, "an EmailSubmission has no property %s", prop)
		}
		now, _ := json.Marshal(current)
		if !jsonEqual(now, value) {
			return invalidProperty(prop, "%s cannot be changed", prop)
		}
	}
	return nil
}

// createSubmission sends one message and records that it was sent. A
// refusal of the client's request is a *setError; anything else that
// stops it is an error.
func createSubmission(ctx context.Context, c *jmap.Call, src *Source, limits jmap.Limits, raw json.RawMessage) (*store.Submission, *setError, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, &setError{Type: "invalidProperties", Description: "an EmailSubmission is an object"}, nil
	}
	for _, prop := range slices.Sorted(maps.Keys(fields)) {
		switch {
		case prop == "identityId", prop == "emailId", prop == "envelope":
		case prop == "undoStatus":
			// The one value it can have may be given.
			var status string
			if json.Unmarshal(fields[prop], &status) != nil || status != "final" {
				return nil, invalidProperty(prop, "a message is sent at once, so undoStatus is final"), nil
			}
		case slices.Contains(submissionServerSet, prop):
			return nil, invalidProperty(prop, "%s is set by the server", prop), nil
		default:
			return nil, invalidProperty(prop, "an EmailSubmission has no property %s", prop), nil
		}
	}

	idRef := func(prop string) (string, *setError) {
		var ref string
		if json.Unmarshal(fields[prop], &ref) != nil || ref == "" {
			return "", invalidProperty(prop, "%s is required", prop)
		}
		id, ok := c.ResolveID(ref)
		if !ok {
			return "", invalidProperty(prop, "nothing was created as %s", ref)
		}
		return id, nil
	}
	identityID, serr := idRef("identityId")
	if serr != nil {
		return nil, serr, nil
	}
	emailID, serr := idRef("emailId")
	if serr != nil {
		return nil, serr, nil
	}
	identities, err := src.Index.Identities(ctx)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(identities, func(id store.Identity) bool { return id.ID == identityID })
	if i < 0 {
		return nil, invalidProperty("identityId", "there is no identity with that id"), nil
	}
	identity := identities[i]
	emails, _, err := src.Index.Emails(ctx, []string{emailID})
	if err != nil {
		return nil, nil, err
	}
	if len(emails) == 0 {
		return nil, invalidProperty("emailId", "there is no message with that id"), nil
	}
	email := emails[0]

	if src.Sender == nil {
		return nil, &setError{Type: "forbiddenToSend", Description: "sending is not set up for this account: its configuration names no smtp server"}, nil
	}
	maxSize := limits.MaxSizeUpload
	if email.Size > maxSize {
		return nil, &setError{Type: "tooLarge", MaxSize: maxSize, Description: fmt.Sprintf("a message may be at most %d bytes", maxSize)}, nil
	}

	r, err := openBlob(ctx, src, messageBlob(email.ID))
	if gone(err) {
		if src.Stale != nil {
			src.Stale()
		}
		return nil, invalidProperty("emailId", "the message is no longer on the mail server"), nil
	}
	if err != nil {
		return nil, nil, err
	}
	data, err := readAllLimited(r, maxSize+1)
	r.Close()
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxSize {
		return nil, &setError{Type: "tooLarge", MaxSize: maxSize, Description: fmt.Sprintf("a message may be at most %d bytes", maxSize)}, nil
	}

	header := parseHeader(data)
	env, serr := envelope(src, identity, header, fields["envelope"])
	if serr != nil {
		return nil, serr, nil
	}

	// The copy in the mailbox keeps who was sent a blind copy; what goes
	// out does not say.
	sent, err := src.Sender.Send(ctx, env, withoutFields(data, "Bcc", "Resent-Bcc"))
	if err != nil {
		serr, err := sendError(src, err, maxSize)
		return nil, serr, err
	}

	sub := store.Submission{
		Identity: identity.ID, Email: email.ID, Thread: email.ThreadID, SendAt: time.Now().Truncate(time.Millisecond),
		MailFrom: env.From, RcptTo: env.To, Delivery: map[string]store.Delivery{},
	}
	for _, to := range env.To {
		sub.Delivery[to] = store.Delivery{SMTPReply: sent.Reply, Delivered: "queued", Displayed: "unknown"}
	}
	// From here on the message has gone, and nothing may report otherwise:
	// a client told that sending failed sends again. If the record cannot
	// be kept, the submission is still reported, under the id it would
	// have had.
	id, err := src.Index.AddSubmission(ctx, sub)
	if err != nil {
		id, err = src.Index.AddSubmission(ctx, sub)
	}
	sub.ID = id
	if err != nil {
		src.log().Error("a message was sent, but the index could not record it", "submission", id, "error", err)
	}
	src.log().Info("message sent", "submission", id, "recipients", len(env.To))
	return &sub, nil, nil
}

// gone reports whether err says that a message, or the folder it was in,
// is no longer on the mail server as the index has it.
func gone(err error) bool {
	return errors.Is(err, errNoBlob) || errors.Is(err, errGone) || errors.Is(err, imapread.ErrNoMessage) ||
		errors.Is(err, imapread.ErrNoFolder) || errors.Is(err, imapread.ErrRenumbered)
}

// envelope works out who a message is from and to, as SMTP carries it:
// the envelope the client gave, or one made from the message's header as
// RFC 8621 (7) says. The header's From must be the identity's, and the
// return address one the configuration allows.
func envelope(src *Source, identity store.Identity, header []field, raw json.RawMessage) (smtpsend.Envelope, *setError) {
	var env smtpsend.Envelope
	allowed := func(addr string) bool {
		return MayUse([]string{identity.Email}, addr) && MayUse(src.Addresses, addr)
	}

	froms := values(header, "From")
	if len(froms) != 1 {
		return env, &setError{Type: "invalidEmail", Properties: []string{"from"}, Description: "the message needs one From field"}
	}
	from := asAddresses(froms[0])
	if len(from) == 0 {
		return env, &setError{Type: "invalidEmail", Properties: []string{"from"}, Description: "the message's From field holds no address"}
	}
	for _, a := range from {
		if !allowed(a.Email) {
			return env, &setError{Type: "forbiddenFrom", Description: "the message is from an address its identity does not allow"}
		}
	}

	if len(raw) > 0 && !isNull(raw) {
		type address struct {
			Email      *string         `json:"email"`
			Parameters json.RawMessage `json:"parameters"`
		}
		var e struct {
			MailFrom *address  `json:"mailFrom"`
			RcptTo   []address `json:"rcptTo"`
		}
		if json.Unmarshal(raw, &e) != nil || e.MailFrom == nil || e.MailFrom.Email == nil || e.RcptTo == nil {
			return env, invalidProperty("envelope", "an envelope has mailFrom and rcptTo")
		}
		noParams := func(p json.RawMessage) bool {
			return len(p) == 0 || isNull(p) || bytes.Equal(bytes.Join(bytes.Fields(p), nil), []byte("{}"))
		}
		if !noParams(e.MailFrom.Parameters) {
			return env, invalidProperty("envelope", "no SMTP parameters are supported")
		}
		env.From = *e.MailFrom.Email
		for _, r := range e.RcptTo {
			if r.Email == nil {
				return env, invalidProperty("envelope", "every recipient needs an email")
			}
			if !noParams(r.Parameters) {
				return env, invalidProperty("envelope", "no SMTP parameters are supported")
			}
			if !slices.Contains(env.To, *r.Email) {
				env.To = append(env.To, *r.Email)
			}
		}
		if !validEmail(env.From) || strings.HasPrefix(env.From, "*@") || !MayUse(src.Addresses, env.From) {
			return env, &setError{Type: "forbiddenMailFrom", Description: "the configuration does not allow that return address"}
		}
	} else {
		// The return address is the Sender's, or else the From's, and must
		// be a single address; one the identity does not allow is replaced
		// with the identity's own.
		list, prop := from, "from"
		if senders := values(header, "Sender"); len(senders) > 1 {
			return env, &setError{Type: "invalidEmail", Properties: []string{"sender"}, Description: "the message has more than one Sender field"}
		} else if len(senders) == 1 {
			list, prop = asAddresses(senders[0]), "sender"
		}
		if len(list) != 1 {
			return env, &setError{Type: "invalidEmail", Properties: []string{prop}, Description: "the message's " + prop + " must name one address to send from"}
		}
		env.From = list[0].Email
		if !allowed(env.From) {
			env.From = identity.Email
		}
		if strings.HasPrefix(env.From, "*@") {
			return env, &setError{Type: "forbiddenMailFrom", Description: "the identity names a whole domain, and the message no single address in it"}
		}
		seen := map[string]bool{}
		for _, name := range []string{"To", "Cc", "Bcc"} {
			for _, v := range values(header, name) {
				for _, a := range asAddresses(v) {
					if key := strings.ToLower(a.Email); !seen[key] {
						seen[key] = true
						env.To = append(env.To, a.Email)
					}
				}
			}
		}
	}

	switch {
	case len(env.To) == 0:
		return env, &setError{Type: "noRecipients", Description: "the message has no recipients"}
	case len(env.To) > maxRecipients:
		return env, &setError{Type: "tooManyRecipients", MaxRecipients: maxRecipients, Description: fmt.Sprintf("a message may have at most %d recipients", maxRecipients)}
	}
	var bad []string
	for _, to := range env.To {
		if !validEmail(to) {
			bad = append(bad, to)
		}
	}
	if len(bad) > 0 {
		return env, &setError{Type: "invalidRecipients", InvalidRecipients: bad, Description: "some recipients are not addresses"}
	}
	return env, nil
}

// sendError turns a failure to send into the client's SetError, or, for a
// failure that is not about this message, an error.
func sendError(src *Source, err error, maxSize int64) (*setError, error) {
	var se *smtpsend.Error
	if !errors.As(err, &se) {
		return nil, err
	}
	said := func(prefix string) string {
		if se.ServerText != "" {
			return prefix + ": " + se.ServerText
		}
		return prefix
	}
	switch se.Kind {
	case smtpsend.Refused:
		switch se.Step {
		case smtpsend.StepTo:
			return &setError{Type: "invalidRecipients", InvalidRecipients: se.Recipients, Description: said("the mail server refused some recipients")}, nil
		case smtpsend.StepFrom:
			return &setError{Type: "forbiddenMailFrom", Description: said("the mail server refused the return address")}, nil
		}
		return &setError{Type: "forbiddenToSend", Description: said("the mail server refused the message")}, nil
	case smtpsend.TooLarge:
		max := se.MaxSize
		if max <= 0 || max > maxSize {
			max = maxSize
		}
		return &setError{Type: "tooLarge", MaxSize: max, Description: said("the message is too large for the mail server")}, nil
	case smtpsend.Temporary:
		return &setError{Type: "forbiddenToSend", Description: said("the mail server is not taking the message now; try again later")}, nil
	case smtpsend.LoginRefused:
		return &setError{Type: "forbiddenToSend", Description: "the mail server refused Kittiwake's login; check the account's password in its configuration"}, nil
	case smtpsend.Unsupported:
		src.log().Warn("sending failed", "error", err)
		return &setError{Type: "forbiddenToSend", Description: "the message could not be sent: " + se.Error()}, nil
	case smtpsend.Uncertain:
		src.log().Warn("the mail server did not confirm a message; it may have been sent", "error", err)
		return &setError{Type: "forbiddenToSend", Description: "the mail server did not confirm the message, so it may have been sent; check before sending it again"}, nil
	}
	src.log().Warn("sending failed", "error", err)
	return &setError{Type: "forbiddenToSend", Description: "the mail server could not be reached; try again later"}, nil
}

// withoutFields returns msg with every header field of the given names
// taken out, folded lines included, and everything else as it was. A
// message that has none of them is returned as it is, without a copy.
func withoutFields(msg []byte, names ...string) []byte {
	named := func(line []byte) bool {
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return false
		}
		field := strings.TrimRight(string(line[:colon]), " \t")
		return slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, field) })
	}

	// Each line of the header, up to and including the empty one.
	header := msg
	found := false
	for rest := msg; len(rest) > 0; {
		line := rest
		if end := bytes.IndexByte(rest, '\n'); end >= 0 {
			line = rest[:end+1]
		}
		rest = rest[len(line):]
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			header = msg[:len(msg)-len(rest)]
			break
		}
		found = found || named(trimmed)
	}
	if !found {
		return msg
	}

	out := make([]byte, 0, len(msg))
	dropping := false
	for rest := header; len(rest) > 0; {
		line := rest
		if end := bytes.IndexByte(rest, '\n'); end >= 0 {
			line = rest[:end+1]
		}
		rest = rest[len(line):]
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) > 0 && (trimmed[0] == ' ' || trimmed[0] == '\t') {
			// A folded line goes the way of the field it belongs to.
			if !dropping {
				out = append(out, line...)
			}
			continue
		}
		if dropping = named(trimmed); !dropping {
			out = append(out, line...)
		}
	}
	return append(out, msg[len(header):]...)
}
