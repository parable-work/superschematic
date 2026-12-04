// Package chatbridge is chat-bridge in Go (D159, D184, #606): a channel
// adapter for a messaging network whose inbound side is a bridge. The app
// sends through the network's API (POST <URL>/v1/messages with a Bearer
// token), and the bridge (RunBridge, below) relays what the network received
// to the app's /webhooks/<slot>/inbound bearing the slot's CALLER_KEY.
// Inbound checks that Bearer key in constant time; the API resolves it to
// this provider's principal, whose role is messages.relay (#744). It mirrors
// src/index.ts, which package.json declares for both.
package chatbridge

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// RelayedMessage is one message the network received, as the bridge relays it.
type RelayedMessage struct {
	ID      string    `json:"id"`
	From    string    `json:"from"`
	Text    string    `json:"text"`
	At      time.Time `json:"at"`
	ReplyTo string    `json:"replyTo,omitempty"`
}

// RelayBody is what the bridge posts to the app's inbound route.
type RelayBody struct {
	Messages []RelayedMessage `json:"messages"`
}

// Definition is the provider a Go server links, over client, or
// http.DefaultClient when none is given.
func Definition(client ...*http.Client) providers.Definition {
	httpClient := http.DefaultClient
	if len(client) > 0 && client[0] != nil {
		httpClient = client[0]
	}
	return providers.MustDefine(providers.Definition{
		Name:        "chat-bridge",
		Implements:  providers.Channel,
		ChannelKind: "chat",
		Config: map[string]providers.SettingSpec{
			"URL":   {Description: "The messaging network's API base URL."},
			"TOKEN": {Secret: true, Description: "The network's API token, which sends."},
			providers.CallerKey: {
				Secret:      true,
				Description: "The key the bridge relays with (#744): the inbound route takes a request that bears it, and the API resolves it to this provider's principal, which may relay messages and nothing else.",
			},
		},
		Role: []string{"messages.relay"},
		Create: func(_ context.Context, settings providers.Settings, pc providers.Context) (any, error) {
			base, err := settings.Text("URL")
			if err != nil {
				return nil, err
			}
			token, err := settings.Secret("TOKEN")
			if err != nil {
				return nil, err
			}
			relayKey, err := settings.Secret(providers.CallerKey)
			if err != nil {
				return nil, err
			}
			return &adapter{
				base:     strings.TrimRight(base, "/"),
				token:    token,
				relayKey: relayKey,
				client:   httpClient,
				log:      pc.Logger,
			}, nil
		},
	})
}

type adapter struct {
	base     string
	token    providers.SecretValue
	relayKey providers.SecretValue
	client   *http.Client
	log      *zap.Logger
}

func (a *adapter) Kind() string { return "chat" }

func (a *adapter) do(ctx context.Context, method, target string, body any, headers map[string]string) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token.Reveal())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return a.client.Do(req)
}

func (a *adapter) Send(ctx context.Context, message providers.OutboundMessage) (providers.SendResult, error) {
	body := map[string]string{"to": message.To, "text": message.Body}
	if message.InReplyTo != "" {
		body["replyTo"] = message.InReplyTo
	}
	headers := map[string]string{}
	if message.IdempotencyKey != "" {
		headers["Idempotency-Key"] = message.IdempotencyKey
	}
	res, err := a.do(ctx, http.MethodPost, a.base+"/v1/messages", body, headers)
	if err != nil {
		return providers.SendResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return providers.SendResult{}, fmt.Errorf("chat-bridge: the network answered %d", res.StatusCode)
	}
	var sent struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(res.Body).Decode(&sent); err != nil {
		return providers.SendResult{}, err
	}
	if a.log != nil {
		a.log.Info("chat message sent", zap.String("messageId", sent.ID))
	}
	return providers.SendResult{ProviderMessageID: sent.ID, State: providers.DeliverySent}, nil
}

func (a *adapter) Health(ctx context.Context) (providers.ChannelHealth, error) {
	res, err := a.do(ctx, http.MethodGet, a.base+"/v1/health", nil, nil)
	if err != nil {
		return providers.ChannelHealth{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return providers.ChannelHealth{OK: false, Detail: fmt.Sprintf("the network answered %d", res.StatusCode)}, nil
	}
	return providers.ChannelHealth{OK: true}, nil
}

func sameText(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (a *adapter) relayed(request providers.WebhookRequest) (RelayBody, error) {
	header := request.Headers["authorization"]
	if header == "" {
		header = request.Headers["Authorization"]
	}
	if !strings.HasPrefix(header, "Bearer ") || !sameText(strings.TrimPrefix(header, "Bearer "), a.relayKey.Reveal()) {
		return RelayBody{}, errors.New("chat-bridge: the request does not bear the relay key")
	}
	var body RelayBody
	if err := json.Unmarshal([]byte(request.Body), &body); err != nil {
		return RelayBody{}, err
	}
	return body, nil
}

func (a *adapter) Inbound(_ context.Context, request providers.WebhookRequest) ([]providers.InboundMessage, error) {
	body, err := a.relayed(request)
	if err != nil {
		return nil, err
	}
	out := make([]providers.InboundMessage, 0, len(body.Messages))
	for _, m := range body.Messages {
		out = append(out, providers.InboundMessage{
			ProviderMessageID: m.ID,
			From:              m.From,
			Body:              m.Text,
			ReceivedAt:        m.At,
			InReplyTo:         m.ReplyTo,
		})
	}
	return out, nil
}

// BridgeOptions are what RunBridge takes.
type BridgeOptions struct {
	// Messages are what the network received to relay to the app.
	Messages []RelayedMessage
	// Inbound is the app's inbound route of the slot: <api>/webhooks/<slot>/inbound.
	Inbound string
	// Key is the relay key, the slot's CALLER_KEY.
	Key string
	// Client reaches the app; http.DefaultClient when nil.
	Client *http.Client
}

// RunBridge relays each message to the app's inbound route, one request each,
// bearing the relay key, and returns how many were relayed.
func RunBridge(ctx context.Context, opts BridgeOptions) (int, error) {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	relayed := 0
	for _, m := range opts.Messages {
		data, err := json.Marshal(RelayBody{Messages: []RelayedMessage{m}})
		if err != nil {
			return relayed, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, opts.Inbound, bytes.NewReader(data))
		if err != nil {
			return relayed, err
		}
		req.Header.Set("Authorization", "Bearer "+opts.Key)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return relayed, err
		}
		_ = res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode > 299 {
			return relayed, fmt.Errorf("chat-bridge: the app answered %d", res.StatusCode)
		}
		relayed++
	}
	return relayed, nil
}

// PollOptions are what PollNetwork takes.
type PollOptions struct {
	URL    string
	Token  string
	After  string
	Client *http.Client
}

// PollNetwork reads events outward from GET <URL>/v1/events[?after=<cursor>]
// until the network answers no cursor or ctx is cancelled.
func PollNetwork(ctx context.Context, opts PollOptions) ([]RelayedMessage, error) {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}
	base := strings.TrimRight(opts.URL, "/")
	after := opts.After
	var out []RelayedMessage
	for ctx.Err() == nil {
		target := base + "/v1/events"
		if after != "" {
			target += "?after=" + url.QueryEscape(after)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return out, err
		}
		req.Header.Set("Authorization", "Bearer "+opts.Token)
		res, err := client.Do(req)
		if err != nil {
			return out, err
		}
		if res.StatusCode < 200 || res.StatusCode > 299 {
			_ = res.Body.Close()
			return out, fmt.Errorf("chat-bridge: the network answered %d", res.StatusCode)
		}
		var page struct {
			Events []RelayedMessage `json:"events"`
			Cursor string           `json:"cursor"`
		}
		err = json.NewDecoder(res.Body).Decode(&page)
		_ = res.Body.Close()
		if err != nil {
			return out, err
		}
		out = append(out, page.Events...)
		if page.Cursor == "" {
			return out, nil
		}
		after = page.Cursor
	}
	return out, ctx.Err()
}
