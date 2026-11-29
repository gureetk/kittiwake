package jmappush

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/gureetk/kittiwake/internal/jmap"
	"github.com/gureetk/kittiwake/internal/push"
	"github.com/gureetk/kittiwake/internal/store"
	"github.com/gureetk/kittiwake/internal/webpush"
)

// stateChange is the message that tells a client what has changed (RFC
// 8620, section 7.1): for each account, the new state of each type.
type stateChange struct {
	Type    string                       `json:"@type"`
	Changed map[string]map[string]string `json:"changed"`
}

// pushVerification is the first message to a new subscription (RFC 8620,
// section 7.2.2). The client proves it can read the address by sending
// the code back.
type pushVerification struct {
	Type           string `json:"@type"`
	SubscriptionID string `json:"pushSubscriptionId"`
	Code           string `json:"verificationCode"`
}

// sendState posts a state change to a subscription.
func (p *Pusher) sendState(ctx context.Context, a *jmap.Account, sub store.Subscription, states map[string]string) error {
	body, err := json.Marshal(stateChange{Type: "StateChange", Changed: map[string]map[string]string{a.ID(): states}})
	if err != nil {
		return err
	}
	return p.post(ctx, a, sub, body)
}

// verify posts the verification message to a new subscription.
func (p *Pusher) verify(ctx context.Context, v verification) {
	body, err := json.Marshal(pushVerification{Type: "PushVerification", SubscriptionID: v.sub.ID, Code: v.sub.Code})
	if err == nil {
		err = p.post(ctx, v.account, v.sub, body, v.sub.Code)
	}
	if err != nil {
		p.failed(ctx, v.account, v.sub.ID, "a push verification", err)
		return
	}
	p.log.Info("sent a push verification", "account", v.account.Name, "device", v.sub.Device, "subscription", v.sub.ID)
}

// post sends one message to a subscription, encrypted to its keys if it
// has any. secrets are kept out of anything the sender reports.
func (p *Pusher) post(ctx context.Context, a *jmap.Account, sub store.Subscription, body []byte, secrets ...string) error {
	msg := push.Message{
		URL:         sub.URL,
		Body:        body,
		ContentType: "application/json; charset=utf-8",
		TTL:         pushTTL,
		Secrets:     secrets,
	}
	if sub.Keys != nil {
		keys, err := webpush.ParseKeys(sub.Keys.P256DH, sub.Keys.Auth)
		if err != nil {
			return err // checked when the subscription was made, so not expected
		}
		if msg.Body, err = webpush.Encrypt(keys, body); err != nil {
			return err
		}
		msg.ContentType = "application/octet-stream"
		msg.Header = http.Header{"Content-Encoding": {"aes128gcm"}}
	}
	return p.sender.Send(ctx, msg, func(err error, wait time.Duration) {
		p.log.Debug("a push message is to be tried again", "account", a.Name, "subscription", sub.ID,
			"error", err, "wait", wait.Round(time.Second).String())
	})
}
