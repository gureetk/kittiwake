package jmapmail

import (
	"context"

	"github.com/gureetk/kittiwake/internal/jmap"
)

// emailCopy is Email/copy (RFC 8621, section 4.7), which copies messages
// from one account to another. RFC 8620 requires the two accounts to
// differ, and each user here has one account, so every call is refused:
// with an unknown account where one is unknown, and otherwise as copying
// within an account, which Email/set does by changing mailboxIds.
func emailCopy(_ context.Context, c *jmap.Call) (any, error) {
	var args struct {
		FromAccountID string `json:"fromAccountId"`
		AccountID     string `json:"accountId"`
	}
	if err := c.Decode(&args); err != nil {
		return nil, err
	}
	if _, ok := c.User.Account(args.FromAccountID); !ok {
		return nil, &jmap.MethodError{Type: "fromAccountNotFound"}
	}
	if _, _, err := account(c, args.AccountID); err != nil {
		return nil, err
	}
	return nil, &jmap.MethodError{Type: "invalidArguments",
		Description: "fromAccountId and accountId are the same account; change a message's mailboxIds with Email/set instead"}
}
