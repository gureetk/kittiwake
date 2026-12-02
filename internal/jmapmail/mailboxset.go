package jmapmail

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/emersion/go-imap/v2"

	"github.com/gureetk/kittiwake/internal/imapread"
	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

// mailboxSet is Mailbox/set (RFC 8621, section 2.5). A mailbox is a folder
// on the server: making one is CREATE, renaming or moving it is RENAME,
// and destroying it DELETE. Folders keep their ids through a rename.
func mailboxSet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args mailboxSetArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	if len(args.Create)+len(args.Update)+len(args.Destroy) > limits.MaxObjectsInSet {
		return nil, &jmap.MethodError{Type: "requestTooLarge"}
	}
	if src.ChangeFolders == nil {
		return nil, errors.New("the account cannot change folders")
	}
	// The changes take turns with the syncs of the index, which would
	// otherwise write a list of folders read before them.
	var out any
	err = src.ChangeFolders(ctx, func(sync func(context.Context, ...string) error) error {
		var err error
		out, err = setMailboxes(ctx, c, src, sync, &args)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

type mailboxSetArgs struct {
	AccountID             string                                `json:"accountId"`
	IfInState             *string                               `json:"ifInState"`
	Create                map[string]json.RawMessage            `json:"create"`
	Update                map[string]map[string]json.RawMessage `json:"update"`
	Destroy               []string                              `json:"destroy"`
	OnDestroyRemoveEmails bool                                  `json:"onDestroyRemoveEmails"`
}

// setMailboxes makes the changes of a Mailbox/set, with sync to bring
// folders up to date in the index.
func setMailboxes(ctx context.Context, c *jmap.Call, src *Source, sync func(context.Context, ...string) error, args *mailboxSetArgs) (any, error) {
	oldState, err := src.Index.State(ctx, store.TypeMailbox)
	if err != nil {
		return nil, err
	}
	if args.IfInState != nil && *args.IfInState != oldState {
		return nil, &jmap.MethodError{Type: "stateMismatch"}
	}
	m := &mailboxes{ctx: ctx, src: src, sync: sync}
	if err := m.load(); err != nil {
		return nil, err
	}

	// Creations may name a parent created in the same call, so they go in
	// rounds until no more can be made.
	created := map[string]any{}
	notCreated := map[string]*jmap.SetError{}
	waiting := slices.Sorted(maps.Keys(args.Create))
	for len(waiting) > 0 {
		var later []string
		for _, cid := range waiting {
			obj, serr, err := m.create(c, args.Create[cid])
			if err != nil {
				return nil, fromServer(err)
			}
			if serr == errParentLater {
				later = append(later, cid)
				continue
			}
			if serr != nil {
				notCreated[cid] = serr
				continue
			}
			created[cid] = obj
			c.Created(cid, obj["id"].(string))
		}
		if len(later) == len(waiting) {
			for _, cid := range later {
				notCreated[cid] = jmap.InvalidProperty("parentId", "there is no mailbox with that parentId")
			}
			break
		}
		waiting = later
	}

	updated := map[string]any{}
	notUpdated := map[string]*jmap.SetError{}
	for _, id := range slices.Sorted(maps.Keys(args.Update)) {
		serr, err := m.update(c, id, args.Update[id])
		if err != nil {
			return nil, fromServer(err)
		}
		if serr != nil {
			notUpdated[id] = serr
			continue
		}
		updated[id] = nil
	}

	destroyed := []string{}
	notDestroyed := map[string]*jmap.SetError{}
	// Deepest first, so that a folder and the folders in it can go
	// together.
	doomed := slices.Clone(args.Destroy)
	sort.SliceStable(doomed, func(i, j int) bool { return m.depth(c, doomed[i]) > m.depth(c, doomed[j]) })
	for _, id := range doomed {
		resolved, serr, err := m.destroy(c, id, args.OnDestroyRemoveEmails)
		if err != nil {
			return nil, fromServer(err)
		}
		if serr != nil {
			notDestroyed[id] = serr
			continue
		}
		destroyed = append(destroyed, resolved)
	}
	if len(destroyed) > 0 {
		// The index lets the folders go, with their messages.
		if err := sync(ctx); err != nil {
			return nil, fromServer(err)
		}
	}

	newState, err := src.Index.State(ctx, store.TypeMailbox)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"accountId":    args.AccountID,
		"oldState":     oldState,
		"newState":     newState,
		"created":      jmap.NullIfEmpty(created),
		"updated":      jmap.NullIfEmpty(updated),
		"destroyed":    jmap.NullIfEmptyList(destroyed),
		"notCreated":   jmap.NullIfEmpty(notCreated),
		"notUpdated":   jmap.NullIfEmpty(notUpdated),
		"notDestroyed": jmap.NullIfEmpty(notDestroyed),
	}, nil
}

// errParentLater marks a creation whose parent is made later in the call.
var errParentLater = &jmap.SetError{Type: "parentLater"}

// mailboxes is the folders as one Mailbox/set sees them, kept up to date
// as it changes them.
type mailboxes struct {
	ctx   context.Context
	src   *Source
	sync  func(context.Context, ...string) error
	list  []store.Mailbox
	delim string
}

func (m *mailboxes) load() error {
	list, err := m.src.Index.Mailboxes(m.ctx)
	if err != nil {
		return err
	}
	m.list = list
	m.delim = "/"
	for _, b := range list {
		if b.Delimiter != "" {
			m.delim = b.Delimiter
			break
		}
	}
	return nil
}

func (m *mailboxes) byID(id string) (store.Mailbox, bool) {
	for _, b := range m.list {
		if b.ID == id {
			return b, true
		}
	}
	return store.Mailbox{}, false
}

func (m *mailboxes) byName(name string) (store.Mailbox, bool) {
	for _, b := range m.list {
		if b.Name == name {
			return b, true
		}
	}
	return store.Mailbox{}, false
}

// children reports whether a folder has folders in it.
func (m *mailboxes) children(name string) bool {
	return slices.ContainsFunc(m.list, func(b store.Mailbox) bool { return strings.HasPrefix(b.Name, name+m.delim) })
}

func (m *mailboxes) depth(c *jmap.Call, id string) int {
	if r, ok := c.ResolveID(id); ok {
		if b, ok := m.byID(r); ok {
			return strings.Count(b.Name, m.delim)
		}
	}
	return 0
}

// mailboxProps are the properties a client may give a mailbox. The others
// are the server's.
var mailboxProps = []string{"name", "parentId", "isSubscribed", "sortOrder", "role"}

// validName reports whether a mailbox name can be a folder's last part.
func (m *mailboxes) validName(name string) bool {
	if name == "" || len(name) > 490 || strings.Contains(name, m.delim) || strings.TrimSpace(name) != name {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || r == '*' || r == '%' })
}

// parentName resolves a parentId to the folder name under which a child
// goes: "" for the top level.
func (m *mailboxes) parentName(c *jmap.Call, raw json.RawMessage) (string, *jmap.SetError) {
	if raw == nil || jmap.IsNull(raw) {
		return "", nil
	}
	var id string
	if err := json.Unmarshal(raw, &id); err != nil {
		return "", jmap.InvalidProperty("parentId", "parentId must be an id or null")
	}
	resolved, ok := c.ResolveID(id)
	if !ok {
		return "", errParentLater
	}
	p, ok := m.byID(resolved)
	if !ok {
		return "", jmap.InvalidProperty("parentId", "there is no mailbox %q", id)
	}
	return p.Name, nil
}

func (m *mailboxes) fullName(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + m.delim + name
}

func (m *mailboxes) create(c *jmap.Call, raw json.RawMessage) (map[string]any, *jmap.SetError, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, &jmap.SetError{Type: "invalidProperties", Description: "a Mailbox is an object"}, nil
	}
	for name := range fields {
		if !slices.Contains(mailboxProps, name) {
			return nil, jmap.InvalidProperty(name, "%s is set by the server", name), nil
		}
	}
	if role, ok := fields["role"]; ok && !jmap.IsNull(role) {
		return nil, jmap.InvalidProperty("role", "a role cannot be given to a folder here"), nil
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil || !m.validName(name) {
		return nil, jmap.InvalidProperty("name", "a mailbox needs a name without %q, leading or trailing space, or control characters", m.delim), nil
	}
	parent, serr := m.parentName(c, fields["parentId"])
	if serr != nil {
		return nil, serr, nil
	}
	subscribe := false
	if raw, ok := fields["isSubscribed"]; ok && !jmap.IsNull(raw) {
		if err := json.Unmarshal(raw, &subscribe); err != nil {
			return nil, jmap.InvalidProperty("isSubscribed", "isSubscribed must be true or false"), nil
		}
	}
	full := m.fullName(parent, name)
	if _, exists := m.byName(full); exists || strings.EqualFold(full, "INBOX") {
		return nil, jmap.InvalidProperty("name", "there is a mailbox with that name there already"), nil
	}

	if err := m.src.Writer.CreateFolder(m.ctx, full); err != nil {
		if serr := refusedFolder(err, "make the folder"); serr != nil {
			m.stale(full) // the index and the server disagree about it
			return nil, serr, nil
		}
		return nil, nil, err
	}
	if subscribe {
		if err := m.src.Writer.Subscribe(m.ctx, full, true); err != nil {
			if refused(err, "") == nil {
				return nil, nil, err
			}
			// Made, but not subscribed to: the client is told so below.
			subscribe = false
		}
	}
	if err := m.sync(m.ctx, full); err != nil {
		return nil, nil, err
	}
	if err := m.load(); err != nil {
		return nil, nil, err
	}
	box, ok := m.byName(full)
	if !ok {
		return nil, nil, errors.New("a folder just made is not in the index")
	}
	if subscribe && !box.Subscribed {
		// A server without LIST-EXTENDED does not say, so the index is
		// told.
		if err := m.src.Index.SetSubscribed(m.ctx, box.ID, true); err != nil {
			return nil, nil, err
		}
	}
	obj := mailboxObjects([]store.Mailbox{box}, nil, m.src.Sender != nil)[box.ID]
	out := map[string]any{"id": box.ID}
	for _, k := range []string{"role", "sortOrder", "totalEmails", "unreadEmails", "totalThreads", "unreadThreads", "myRights"} {
		out[k] = obj[k]
	}
	out["isSubscribed"] = subscribe
	return out, nil, nil
}

func (m *mailboxes) update(c *jmap.Call, id string, patch map[string]json.RawMessage) (*jmap.SetError, error) {
	resolved, ok := c.ResolveID(id)
	if !ok {
		return errNotFound, nil
	}
	box, ok := m.byID(resolved)
	if !ok {
		return errNotFound, nil
	}
	for name := range patch {
		if !slices.Contains(mailboxProps, name) {
			return jmap.InvalidProperty(name, "%s is set by the server", name), nil
		}
	}
	if raw, ok := patch["role"]; ok {
		want := any(nil)
		if box.Role != "" {
			want = box.Role
		}
		var got any
		if err := json.Unmarshal(raw, &got); err != nil || got != want {
			return jmap.InvalidProperty("role", "a folder's role cannot be changed here"), nil
		}
	}

	// Where the folder is to be: its name and parent as they are, unless
	// the patch changes them.
	obj := mailboxObjects(m.list, nil, m.src.Sender != nil)[box.ID]
	name := obj["name"].(string)
	parent := ""
	if p, ok := obj["parentId"].(string); ok {
		pb, _ := m.byID(p)
		parent = pb.Name
	}
	if raw, ok := patch["name"]; ok {
		if err := json.Unmarshal(raw, &name); err != nil || !m.validName(name) {
			return jmap.InvalidProperty("name", "a mailbox needs a name without %q, leading or trailing space, or control characters", m.delim), nil
		}
	}
	if raw, ok := patch["parentId"]; ok {
		p, serr := m.parentName(c, raw)
		if serr == errParentLater {
			serr = jmap.InvalidProperty("parentId", "there is no mailbox with that parentId")
		}
		if serr != nil {
			return serr, nil
		}
		if p == box.Name || strings.HasPrefix(p, box.Name+m.delim) {
			return jmap.InvalidProperty("parentId", "a mailbox cannot go inside itself"), nil
		}
		parent = p
	}
	full := m.fullName(parent, name)
	if full != box.Name {
		if box.Role == "inbox" {
			return &jmap.SetError{Type: "forbidden", Description: "the inbox cannot be renamed or moved"}, nil
		}
		if _, exists := m.byName(full); exists || strings.EqualFold(full, "INBOX") {
			return jmap.InvalidProperty("name", "there is a mailbox with that name there already"), nil
		}
		err := m.src.Writer.RenameFolder(m.ctx, box.Name, full)
		if errors.Is(err, imapread.ErrNoFolder) {
			m.stale(box.Name)
			return errNotFound, nil
		}
		if serr := refusedFolder(err, "rename the folder"); serr != nil {
			m.stale(full)
			return serr, nil
		}
		if err != nil {
			return nil, err
		}
		if err := m.src.Index.RenameMailbox(m.ctx, box.Name, full, m.delim); err != nil {
			return nil, err
		}
		if err := m.load(); err != nil {
			return nil, err
		}
		box, _ = m.byID(box.ID)
	}

	if raw, ok := patch["isSubscribed"]; ok {
		var on bool
		if err := json.Unmarshal(raw, &on); err != nil {
			return jmap.InvalidProperty("isSubscribed", "isSubscribed must be true or false"), nil
		}
		if on != box.Subscribed {
			if err := m.src.Writer.Subscribe(m.ctx, box.Name, on); err != nil {
				if serr := refused(err, "change the subscription"); serr != nil {
					return serr, nil
				}
				return nil, err
			}
			if err := m.src.Index.SetSubscribed(m.ctx, box.ID, on); err != nil {
				return nil, err
			}
		}
	}
	// sortOrder is accepted and not kept: the server orders folders by
	// role, as it reports.
	return nil, nil
}

func (m *mailboxes) destroy(c *jmap.Call, id string, removeEmails bool) (string, *jmap.SetError, error) {
	resolved, ok := c.ResolveID(id)
	if !ok {
		return "", errNotFound, nil
	}
	box, ok := m.byID(resolved)
	if !ok {
		return "", errNotFound, nil
	}
	switch {
	case box.Role == "inbox":
		return "", &jmap.SetError{Type: "forbidden", Description: "the inbox cannot be destroyed"}, nil
	case m.children(box.Name):
		return "", &jmap.SetError{Type: "mailboxHasChild", Description: "the mailbox holds other mailboxes"}, nil
	}
	if !removeEmails {
		// Deleting a folder deletes what is in it, and the index may not
		// know all that is: so the server is asked, and not the index.
		held, err := m.holdsMail(box)
		switch {
		case errors.Is(err, imapread.ErrNoFolder):
			m.stale(box.Name)
			return "", errNotFound, nil
		case err != nil:
			return "", nil, err
		case held:
			m.stale(box.Name)
			return "", &jmap.SetError{Type: "mailboxHasEmail", Description: "the mailbox holds messages; set onDestroyRemoveEmails to destroy them with it"}, nil
		}
	}
	err := m.src.Writer.DeleteFolder(m.ctx, box.Name)
	if errors.Is(err, imapread.ErrNoFolder) {
		m.stale(box.Name)
		return "", errNotFound, nil
	}
	if serr := refusedFolder(err, "delete the folder"); serr != nil {
		m.stale(box.Name)
		return "", serr, nil
	}
	if err != nil {
		return "", nil, err
	}
	m.list = slices.DeleteFunc(m.list, func(b store.Mailbox) bool { return b.ID == box.ID })
	return box.ID, nil, nil
}

// refusedFolder is refused for a change to a folder, where the server's
// response code can say more precisely what is wrong.
func refusedFolder(err error, what string) *jmap.SetError {
	serr := refused(err, what)
	var r *imapread.Refusal
	if errors.As(err, &r) {
		switch r.Code {
		case imap.ResponseCodeAlreadyExists:
			return jmap.InvalidProperty("name", "there is a folder with that name on the mail server already")
		case imap.ResponseCodeHasChildren:
			return &jmap.SetError{Type: "mailboxHasChild", Description: serr.Description}
		}
	}
	return serr
}

// holdsMail asks the mail server whether a folder holds mail.
//
// The index can be behind the server: mail may have arrived since the last
// sync, and a folder that has not been indexed yet looks empty. A message
// marked \Deleted does not count. The index leaves such messages out, so no
// client has them, and a folder that held nothing else could otherwise
// never be destroyed.
func (m *mailboxes) holdsMail(box store.Mailbox) (bool, error) {
	if !box.Selectable {
		return false, nil
	}
	uids, err := m.src.Reader.Search(m.ctx, box.Name, 0, &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagDeleted}})
	if err != nil {
		return false, err
	}
	return len(uids) > 0, nil
}

func (m *mailboxes) stale(folder string) {
	if m.src.Changed != nil {
		m.src.Changed(folder)
	}
}
