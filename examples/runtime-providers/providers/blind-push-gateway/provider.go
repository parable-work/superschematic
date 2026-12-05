// Package blindpushgateway is blind-push-gateway in Go (D159, D184, #932): a
// blind mobile push wake HTTP client adapter that posts opaque wakes to
// <URL>/v1/wake authenticated with a capability bearer token.
package blindpushgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// Definition is the provider a Go server links, over client (or
// http.DefaultClient when omitted).
func Definition(client ...*http.Client) providers.Definition {
	httpClient := http.DefaultClient
	if len(client) > 0 && client[0] != nil {
		httpClient = client[0]
	}
	return providers.MustDefine(providers.Definition{
		Name:        "blind-push-gateway",
		Implements:  providers.Channel,
		ChannelKind: "push",
		Config: map[string]providers.SettingSpec{
			"URL":   {Description: "Base URL of the stateless blind push gateway (for example, a shared APNs/FCM distributor)."},
			"TOKEN": {Secret: true, Description: "Capability bearer token authenticating POST /v1/wake requests to the gateway."},
		},
		Create: func(_ context.Context, settings providers.Settings, _ providers.Context) (any, error) {
			base, err := settings.Text("URL")
			if err != nil {
				return nil, err
			}
			token, err := settings.Secret("TOKEN")
			if err != nil {
				return nil, err
			}
			return &adapter{
				base:   strings.TrimRight(base, "/"),
				token:  token,
				client: httpClient,
			}, nil
		},
	})
}

type adapter struct {
	base   string
	token  providers.SecretValue
	client *http.Client
}

func (a *adapter) Kind() string                                { return "push" }
func (a *adapter) DeliveryMode() providers.ChannelDeliveryMode { return providers.DeliveryModeWake }

type wakeRequest struct {
	DeviceHandle   string                 `json:"deviceHandle"`
	Platform       providers.PushPlatform `json:"platform"`
	WakeID         string                 `json:"wakeId"`
	Priority       providers.WakePriority `json:"priority"`
	Badge          *int                   `json:"badge,omitempty"`
	IdempotencyKey string                 `json:"idempotencyKey,omitempty"`
}

func (a *adapter) SendWake(ctx context.Context, wake providers.OutboundWake) (providers.WakeSendResult, error) {
	body, err := json.Marshal(wakeRequest{
		DeviceHandle:   wake.DeviceHandle,
		Platform:       wake.Platform,
		WakeID:         wake.WakeID,
		Priority:       wake.Priority,
		Badge:          wake.Badge,
		IdempotencyKey: wake.IdempotencyKey,
	})
	if err != nil {
		return providers.WakeSendResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base+"/v1/wake", bytes.NewReader(body))
	if err != nil {
		return providers.WakeSendResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token.Reveal())
	req.Header.Set("Content-Type", "application/json")
	if wake.IdempotencyKey != "" {
		req.Header.Set("Idempotency-Key", wake.IdempotencyKey)
	}
	res, err := a.client.Do(req)
	if err != nil {
		return providers.WakeSendResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusGone {
		return providers.WakeSendResult{
			State:        providers.DeliveryFailed,
			TokenInvalid: true,
		}, nil
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return providers.WakeSendResult{}, fmt.Errorf("blind-push-gateway: gateway answered %d", res.StatusCode)
	}
	var sent struct {
		ID           string `json:"id"`
		TokenInvalid bool   `json:"tokenInvalid"`
	}
	if err := json.NewDecoder(res.Body).Decode(&sent); err != nil {
		return providers.WakeSendResult{}, err
	}
	if sent.TokenInvalid {
		return providers.WakeSendResult{
			ProviderMessageID: sent.ID,
			State:             providers.DeliveryFailed,
			TokenInvalid:      true,
		}, nil
	}
	id := sent.ID
	if id == "" {
		id = wake.WakeID
	}
	return providers.WakeSendResult{
		ProviderMessageID: id,
		State:             providers.DeliverySent,
	}, nil
}

func (a *adapter) Health(ctx context.Context) (providers.ChannelHealth, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.base+"/v1/health", nil)
	if err != nil {
		return providers.ChannelHealth{}, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token.Reveal())
	res, err := a.client.Do(req)
	if err != nil {
		return providers.ChannelHealth{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return providers.ChannelHealth{OK: false, Detail: fmt.Sprintf("gateway answered %d", res.StatusCode)}, nil
	}
	return providers.ChannelHealth{OK: true}, nil
}
