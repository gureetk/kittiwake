package jmapmail

import (
	"context"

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

	all := mailboxObjects(boxes, counts, src.Sender != nil)
	list, notFound := getList(args.IDs, props, boxes, func(b store.Mailbox) map[string]any { return all[b.ID] })
	return map[string]any{"accountId": args.AccountID, "state": state, "list": list, "notFound": notFound}, nil
}

// mailboxObjects makes the JMAP Mailbox objects, by id, each named and
// placed under its parent as store.Places says.
//
// The messages in a mailbox that holds mail can be marked, moved and
// deleted, and folders other than the inbox renamed and deleted. With
// sending, the messages in it can be sent.
func mailboxObjects(boxes []store.Mailbox, counts map[string]store.Counts, sending bool) map[string]map[string]any {
	places := store.Places(boxes)
	out := make(map[string]map[string]any, len(boxes))
	for _, b := range boxes {
		name, parent := places[b.ID].Name, any(nil)
		if p := places[b.ID].Parent; p != "" {
			parent = p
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
				"mayAddItems":    b.Selectable,
				"mayRemoveItems": b.Selectable,
				"maySetSeen":     b.Selectable,
				"maySetKeywords": b.Selectable,
				"mayCreateChild": true,
				"mayRename":      b.Role != "inbox",
				"mayDelete":      b.Role != "inbox",
				"maySubmit":      submit,
			},
			"isSubscribed": b.Subscribed,
		}
	}
	return out
}
