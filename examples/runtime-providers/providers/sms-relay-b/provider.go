// Package smsrelayb is sms-relay-b in Go (D159, D184): a second SMS
// channel adapter, for a relay of another shape: form posts to
// <URL>/accounts/<ACCOUNT>/send with basic authentication, and no
// callbacks. An environment swaps sms-relay-a for it by its config alone:
// the slot's value and the settings this one reads.
package smsrelayb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// Definition uses the registry's provider client unless the package supplies an override.
func Definition(client ...*http.Client) providers.Definition {
	return providers.MustDefine(providers.Definition{
		Name:        "sms-relay-b",
		Implements:  providers.Channel,
		ChannelKind: "sms",
		Config: map[string]providers.SettingSpec{
			"URL":     {Description: "The relay's base URL."},
			"ACCOUNT": {Description: "The account messages are sent under."},
			"TOKEN":   {Secret: true, Description: "The account's auth token."},
		},
		Create: func(_ context.Context, settings providers.Settings, pc providers.Context) (any, error) {
			base, err := settings.Text("URL")
			if err != nil {
				return nil, err
			}
			account, err := settings.Text("ACCOUNT")
			if err != nil {
				return nil, err
			}
			token, err := settings.Secret("TOKEN")
			if err != nil {
				return nil, err
			}
			return &adapter{base: strings.TrimRight(base, "/"), account: account, token: token, client: pc.HTTPClient(client...)}, nil
		},
	})
}

type adapter struct {
	base, account string
	token         providers.SecretValue
	client        *http.Client
}

func (a *adapter) Kind() string { return "sms" }

func (a *adapter) request(ctx context.Context, method, path, form string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, strings.NewReader(form))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(a.account, a.token.Reveal())
	if form != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return a.client.Do(req)
}

func (a *adapter) Send(ctx context.Context, message providers.OutboundMessage) (providers.SendResult, error) {
	form := url.Values{"To": {message.To}, "Body": {message.Body}}
	res, err := a.request(ctx, http.MethodPost, "/accounts/"+url.PathEscape(a.account)+"/send", form.Encode())
	if err != nil {
		return providers.SendResult{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if err := providers.CheckHTTPStatus("sms-relay-b: the relay", res.StatusCode); err != nil {
		return providers.SendResult{}, err
	}
	var sent struct {
		SID string `json:"sid"`
	}
	if err := json.NewDecoder(res.Body).Decode(&sent); err != nil {
		return providers.SendResult{}, err
	}
	return providers.SendResult{ProviderMessageID: sent.SID, State: providers.DeliverySent}, nil
}

func (a *adapter) Health(ctx context.Context) (providers.ChannelHealth, error) {
	res, err := a.request(ctx, http.MethodGet, "/accounts/"+url.PathEscape(a.account), "")
	if err != nil {
		return providers.ChannelHealth{}, err
	}
	return providers.HTTPHealth("the relay", res), nil
}
