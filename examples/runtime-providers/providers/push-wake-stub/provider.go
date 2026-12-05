// Package pushwakestub is push-wake-stub in Go (D159, D184, #932): a local
// mobile push wake channel adapter that records blind wakes in memory and
// marks configured handles as unregistered (TokenInvalid: true).
package pushwakestub

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
)

// Sink collects blind wakes delivered by the stub adapter.
type Sink struct {
	mu    sync.Mutex
	wakes []providers.OutboundWake
}

// Wakes returns a copy of all recorded wakes, oldest first.
func (s *Sink) Wakes() []providers.OutboundWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]providers.OutboundWake, len(s.wakes))
	copy(out, s.wakes)
	return out
}

func (s *Sink) record(wake providers.OutboundWake) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wakes = append(s.wakes, wake)
	return len(s.wakes)
}

// Definition is the provider a Go server links, recording into sink (or a
// private sink when nil).
func Definition(sink ...*Sink) providers.Definition {
	target := &Sink{}
	if len(sink) > 0 && sink[0] != nil {
		target = sink[0]
	}
	return providers.MustDefine(providers.Definition{
		Name:        "push-wake-stub",
		Implements:  providers.Channel,
		ChannelKind: "push",
		Config: map[string]providers.SettingSpec{
			"INVALID_TOKENS": {
				Optional:    true,
				Description: "Comma-separated device handles treated as unregistered (tokenInvalid: true).",
			},
		},
		Create: func(_ context.Context, settings providers.Settings, _ providers.Context) (any, error) {
			raw, _, err := settings.OptionalText("INVALID_TOKENS")
			if err != nil {
				return nil, err
			}
			invalid := map[string]bool{}
			for _, part := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					invalid[trimmed] = true
				}
			}
			return &adapter{sink: target, invalid: invalid}, nil
		},
	})
}

type adapter struct {
	sink    *Sink
	invalid map[string]bool
}

func (a *adapter) Kind() string                                { return "push" }
func (a *adapter) DeliveryMode() providers.ChannelDeliveryMode { return providers.DeliveryModeWake }

func (a *adapter) SendWake(_ context.Context, wake providers.OutboundWake) (providers.WakeSendResult, error) {
	n := a.sink.record(wake)
	if a.invalid[wake.DeviceHandle] {
		return providers.WakeSendResult{
			State:        providers.DeliveryFailed,
			TokenInvalid: true,
		}, nil
	}
	return providers.WakeSendResult{
		ProviderMessageID: fmt.Sprintf("stub-wake-%d", n),
		State:             providers.DeliverySent,
	}, nil
}

func (a *adapter) Health(_ context.Context) (providers.ChannelHealth, error) {
	return providers.ChannelHealth{OK: true}, nil
}
