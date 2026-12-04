package providers

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type stubKindChannel struct{ kind string }

func (s stubKindChannel) Kind() string { return s.kind }
func (s stubKindChannel) Send(context.Context, OutboundMessage) (SendResult, error) {
	return SendResult{ProviderMessageID: "1", State: DeliverySent}, nil
}
func (s stubKindChannel) Health(context.Context) (ChannelHealth, error) {
	return ChannelHealth{OK: true}, nil
}

func TestDefineValidatesChannelKind(t *testing.T) {
	create := func(context.Context, Settings, Context) (any, error) { return stubKindChannel{kind: "email"}, nil }
	def, err := Define(Definition{Name: "mail-relay", Implements: Channel, ChannelKind: "email", Create: create})
	if err != nil || def.ChannelKind != "email" {
		t.Fatalf("Define valid channelKind: %+v, %v", def, err)
	}
	for _, tc := range []struct {
		name string
		d    Definition
		want string
	}{
		{"non-channel", Definition{Name: "box", Implements: Sandbox, ChannelKind: "email", Create: create}, "channelKind is only valid on a channel provider"},
		{"inapp", Definition{Name: "inbox", Implements: Channel, ChannelKind: "inapp", Create: create}, "inapp is the built-in inbox"},
		{"uppercase", Definition{Name: "mail-relay", Implements: Channel, ChannelKind: "Email", Create: create}, "lower-case"},
		{"underscore", Definition{Name: "mail-relay", Implements: Channel, ChannelKind: "web_push", Create: create}, "lower-case"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var contract *ContractError
			if _, err := Define(tc.d); !errors.As(err, &contract) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Define(%s) = %v, want %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestCheckManifestAndInstanceEnforceChannelKind(t *testing.T) {
	create := func(context.Context, Settings, Context) (any, error) { return stubKindChannel{kind: "email"}, nil }
	def := MustDefine(Definition{Name: "mail-relay", Implements: Channel, ChannelKind: "email", Create: create})
	manifest := Manifest{Name: "mail-relay", Implements: "channel", ChannelKind: "email"}

	if err := CheckManifest(manifest, def, stubKindChannel{kind: "email"}); err != nil {
		t.Fatalf("matching channelKind: %v", err)
	}
	if err := CheckManifest(Manifest{Name: "mail-relay", Implements: "channel", ChannelKind: "sms"}, def, nil); err == nil || !strings.Contains(err.Error(), "channelKind") {
		t.Fatalf("mismatched manifest channelKind: %v", err)
	}
	if err := CheckManifest(Manifest{Name: "mail-relay", Implements: "channel"}, def, nil); err == nil || !strings.Contains(err.Error(), "channelKind") {
		t.Fatalf("missing manifest channelKind: %v", err)
	}
	if err := CheckManifest(manifest, def, stubKindChannel{kind: "sms"}); err == nil || !strings.Contains(err.Error(), `declares channelKind "email", and the provider has kind "sms"`) {
		t.Fatalf("mismatched instance kind: %v", err)
	}
}
