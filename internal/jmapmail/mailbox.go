package jmapmail

import (
	"context"
	"slices"
	"strings"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/store"
)

var mailboxProperties = []string{
	"id", "name", "parentId", "role", "sortOrder",
	"totalEmails", "unreadEmails", "totalThreads", "unreadThreads",
	"myRights", "isSubscribed",
}

// roleOrder puts the usual folders first, in the order mail apps tend to
// show them. Clients sort by sortOrder and then by name.
var roleOrder = map[string]int{"inbox": 1, "drafts": 2, "sent": 3, "archive": 4, "junk": 5, "trash": 6}

func mailboxGet(ctx context.Context, c *jmap.Call, limits jmap.Limits) (any, error) {
	var args getArgs
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	_, src, err := account(c, args.AccountID)
	if err != nil {
		return nil, err
	}
	props, err := properties(args.Properties, mailboxProperties, nil, "id")
	if err != nil {
		return nil, err
	}
	if args.IDs != nil && len(*args.IDs) > limits.MaxObjectsInGet {
		return nil, tooLarge
	}
	boxes, counts, state, err := src.Index.MailboxCounts(ctx)
	if err != nil {
		return nil, err
	}

	all := mailboxObjects(boxes, counts, src.Writer != nil, src.Sender != nil)
	list := []map[string]any{}
	notFound := []string{}
	if args.IDs == nil {
		for _, b := range boxes {
			list = append(list, pick(all[b.ID], props))
		}
	} else {
		for _, id := range *args.IDs {
			if obj, ok := all[id]; ok {
				list = append(list, pick(obj, props))
			} else if !slices.Contains(notFound, id) {
				notFound = append(notFound, id)
			}
		}
	}
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

// mailboxObjects makes the JMAP Mailbox objects, by id.
//
// IMAP names a folder by its whole path. JMAP names it by its last part and
// points to its parent. A folder whose parent the server does not list
// hangs from the nearest ancestor it does, and its name keeps the parts in
// between.
//
// With writable, the messages in a mailbox that holds mail can be marked,
// moved and deleted, and folders other than the inbox renamed and deleted.
// With sending, the messages in it can be sent.
func mailboxObjects(boxes []store.Mailbox, counts map[string]store.Counts, writable, sending bool) map[string]map[string]any {
	byName := make(map[string]store.Mailbox, len(boxes))
	for _, b := range boxes {
		byName[b.Name] = b
	}
	out := make(map[string]map[string]any, len(boxes))
	for _, b := range boxes {
		name, parent := b.Name, any(nil)
		if b.Delimiter != "" {
			parts := strings.Split(b.Name, b.Delimiter)
			for i := len(parts) - 1; i > 0; i-- {
				if p, ok := byName[strings.Join(parts[:i], b.Delimiter)]; ok {
					name, parent = strings.Join(parts[i:], b.Delimiter), p.ID
					break
				}
			}
		}
		var role any
		if b.Role != "" {
			role = b.Role
		}
		order := 10
		if o, ok := roleOrder[b.Role]; ok {
			order = o
		}
		n := counts[b.ID]
		items := writable && b.Selectable
		folder := writable && b.Role != "inbox"
		submit := sending && b.Selectable
		out[b.ID] = map[string]any{
			"id":            b.ID,
			"name":          name,
			"parentId":      parent,
			"role":          role,
			"sortOrder":     order,
			"totalEmails":   n.Emails,
			"unreadEmails":  n.Unread,
			"totalThreads":  n.Threads,
			"unreadThreads": n.UnreadThreads,
			"myRights": map[string]bool{
				"mayReadItems":   b.Selectable,
				"mayAddItems":    items,
				"mayRemoveItems": items,
				"maySetSeen":     items,
				"maySetKeywords": items,
				"mayCreateChild": writable,
				"mayRename":      folder,
				"mayDelete":      folder,
				"maySubmit":      submit,
			},
			"isSubscribed": b.Subscribed,
		}
	}
	return out
}
