// Package blindpushgateway is blind-push-gateway in Go (D159, D184, #932): a
// blind mobile push wake HTTP client adapter that posts opaque wakes to
// <URL>/v1/wake authenticated with a capability bearer token.
package blindpushgateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// Definition uses the registry's provider client unless the package supplies an override.
func Definition(client ...*http.Client) providers.Definition {
	return providers.MustDefine(providers.Definition{
		Name:        "blind-push-gateway",
		Implements:  providers.Channel,
		ChannelKind: "push",
		Config: map[string]providers.SettingSpec{
			"URL":   {Description: "Base URL of the stateless blind push gateway (for example, a shared APNs/FCM distributor)."},
			"TOKEN": {Secret: true, Description: "Capability bearer token authenticating POST /v1/wake requests to the gateway."},
		},
		Create: func(_ context.Context, settings providers.Settings, pc providers.Context) (any, error) {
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
				client: pc.HTTPClient(client...),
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
	body := wakeRequest{
		DeviceHandle:   wake.DeviceHandle,
		Platform:       wake.Platform,
		WakeID:         wake.WakeID,
		Priority:       wake.Priority,
		Badge:          wake.Badge,
		IdempotencyKey: wake.IdempotencyKey,
	}
	headers := map[string]string{"Authorization": "Bearer " + a.token.Reveal()}
	if wake.IdempotencyKey != "" {
		headers["Idempotency-Key"] = wake.IdempotencyKey
	}
	res, err := providers.DoJSON(ctx, a.client, http.MethodPost, a.base+"/v1/wake", body, headers)
	if err != nil {
		return providers.WakeSendResult{}, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusGone {
		return providers.WakeSendResult{
			State:        providers.DeliveryFailed,
			TokenInvalid: true,
		}, nil
	}
	if err := providers.CheckHTTPStatus("blind-push-gateway: gateway", res.StatusCode); err != nil {
		return providers.WakeSendResult{}, err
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
	res, err := providers.DoJSON(ctx, a.client, http.MethodGet, a.base+"/v1/health", nil, map[string]string{"Authorization": "Bearer " + a.token.Reveal()})
	if err != nil {
		return providers.ChannelHealth{}, err
	}
	return providers.HTTPHealth("gateway", res), nil
}
