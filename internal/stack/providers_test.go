package stack_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// providerShop is the shop whose shop-api names a channel adapter in its
// slot SMS (D159), from two SMS relays of two shapes: relay-a reads a URL
// and a token, relay-b an account as well. With notices, shop-api uses a
// feature that needs a channel adapter. env sets each environment's env of
// shop-api.
func providerShop(notices bool, env map[string]map[string]ir.EnvValue) (*ir.Stack, []stack.Service) {
	s, services := shop()
	api := service(services, "shop-api")
	api.ProviderSlots = map[string]string{"SMS": ir.RuntimeChannel, "VAULT": ir.RuntimeCredentials}
	api.Providers = []*ir.RuntimeProvider{
		{Name: "relay-a", Implements: ir.RuntimeChannel, Package: "@example/relay-a", Operations: []string{"send", "health"}, Config: []ir.ProviderConfigKey{{Key: "TOKEN", Secret: true}, {Key: "URL"}}},
		{Name: "relay-b", Implements: ir.RuntimeChannel, Package: "@example/relay-b", Operations: []string{"send", "health"}, Config: []ir.ProviderConfigKey{{Key: "ACCOUNT"}, {Key: "SENDER", Optional: true}, {Key: "TOKEN", Secret: true}, {Key: "URL"}}},
		{Name: "vault", Implements: ir.RuntimeCredentials, Package: "@example/vault", Operations: []string{"list", "resolve"}},
	}
	api.Config.Fields = append(api.Config.Fields,
		stack.ConfigField{Name: "SMS"},
		stack.ConfigField{Name: "SMS_URL"},
		stack.ConfigField{Name: "SMS_ACCOUNT"},
		stack.ConfigField{Name: "SMS_TOKEN", Secret: true},
		stack.ConfigField{Name: "VAULT"},
	)
	if notices {
		api.Features = []ir.RuntimeFeatureUse{{Feature: "notices", Interface: ir.RuntimeChannel}}
	}
	for name, values := range env {
		settings := settingsFor(s.Environment(name), stacktest.Of(stacktest.ShopAPI))
		if settings.Env == nil {
			settings.Env = map[string]ir.EnvValue{}
		}
		for key, value := range values {
			settings.Env[key] = value
		}
	}
	return s, services
}

func literal(v string) ir.EnvValue { return ir.EnvValue{Value: v} }

func providersOf(env *ir.ResolvedEnvironment, deployable string) string {
	var got []string
	for _, p := range env.Deployable(deployable).Providers {
		got = append(got, p.Slot+"="+p.Provider+"("+p.Interface+","+p.Package+","+p.Service+")")
	}
	return strings.Join(got, " ")
}

// TestAnEnvironmentNamesTheProviderOfEachSlot (D159): each environment
// binds shop-api's slot SMS to a provider and its settings, and the
// resolved deployable lists the provider. Staging and Production use two
// relays, and only their env differs.
func TestAnEnvironmentNamesTheProviderOfEachSlot(t *testing.T) {
	s, services := providerShop(true, map[string]map[string]ir.EnvValue{
		"Staging":    {"SMS": literal("relay-a"), "SMS_URL": literal("http://relay-a.test")},
		"Production": {"SMS": literal("relay-b"), "SMS_URL": literal("https://relay-b.test"), "SMS_ACCOUNT": literal("AC1"), "VAULT": literal("vault")},
	})
	reg := assemble(t)
	if got := providersOf(mustResolve(t, reg, s, services, "Staging"), "shop-api"); got != "SMS=relay-a(channel,@example/relay-a,shop-api)" {
		t.Errorf("Staging's shop-api uses %s", got)
	}
	if got := providersOf(mustResolve(t, reg, s, services, "Production"), "shop-api"); got != "SMS=relay-b(channel,@example/relay-b,shop-api) VAULT=vault(credentials,@example/vault,shop-api)" {
		t.Errorf("Production's shop-api uses %s", got)
	}
}

// TestAFeatureNeedsAProviderOfItsInterface (D159): shop-api uses a
// feature that needs a channel adapter, so an environment that runs it
// with SMS unset is refused, naming the feature, the interface, the slot
// and the providers that fill it. Without the feature, the same
// environment resolves with no provider.
func TestAFeatureNeedsAProviderOfItsInterface(t *testing.T) {
	s, services := providerShop(true, nil)
	_, errs := resolve(t, assemble(t), s, services, "Staging")
	mustFail(t, errs, stack.CodeNoProvider, "environment Staging runs server shop-api, whose API shop-api uses notices, which needs a channel adapter, and the environment configures none: set SMS to one of relay-a, relay-b in its env")

	s, services = providerShop(true, nil)
	service(services, "shop-api").ProviderSlots = nil
	_, errs = resolve(t, assemble(t), s, services, "Staging")
	mustFail(t, errs, stack.CodeNoProvider, "uses notices, which needs a channel adapter", "declare a slot of channel with @providers on its @envVars class")

	s, services = providerShop(false, nil)
	if got := providersOf(mustResolve(t, assemble(t), s, services, "Staging"), "shop-api"); got != "" {
		t.Errorf("shop-api with no feature and no slot set uses %s", got)
	}
}

// TestAFeatureWithNoProviderIsOneRefusal (#1130): an environment that runs
// shop-api's server and its jobs with SMS unset is refused once for the
// feature, naming every deployable it holds for, not once per deployable.
func TestAFeatureWithNoProviderIsOneRefusal(t *testing.T) {
	s, services := providerShop(true, nil)
	service(services, "shop-api").Jobs = []ir.Job{{Name: "Digest"}, {Name: "Prune"}}
	_, errs := resolve(t, assemble(t), s, services, "Staging")
	got := errs.Of(stack.CodeNoProvider)
	if len(got) != 1 {
		t.Fatalf("%d no-provider refusals, want one:\n%v", len(got), errs)
	}
	want := "environment Staging runs server shop-api, job shop-api-digest and job shop-api-prune, whose API shop-api uses notices, which needs a channel adapter, and the environment configures none: set SMS to one of relay-a, relay-b in its env (D159)"
	if got[0].Message != want {
		t.Errorf("refusal = %q, want %q", got[0].Message, want)
	}
}

// TestEmailConfirmationRequiresAnEmailChannelProvider (#815): a feature that
// names a ChannelKind (email confirmation needing "email") is not satisfied by
// an SMS-only channel provider or a channel provider with no channelKind, and
// only passes once an email channel provider is configured. Plain
// notifications (no ChannelKind) still accept an SMS-only channel provider.
func TestEmailConfirmationRequiresAnEmailChannelProvider(t *testing.T) {
	build := func(features []ir.RuntimeFeatureUse, includeMail bool, env map[string]ir.EnvValue) (*ir.Stack, []stack.Service) {
		s, services := providerShop(false, map[string]map[string]ir.EnvValue{"Staging": env})
		api := service(services, "shop-api")
		api.ProviderSlots["MAIL"] = ir.RuntimeChannel
		api.Providers = []*ir.RuntimeProvider{
			{Name: "sms-relay", Implements: ir.RuntimeChannel, ChannelKind: "sms", Package: "@example/sms-relay", Operations: []string{"send", "health"}, Config: []ir.ProviderConfigKey{{Key: "URL"}}},
			{Name: "untyped-relay", Implements: ir.RuntimeChannel, Package: "@example/untyped-relay", Operations: []string{"send", "health"}, Config: []ir.ProviderConfigKey{{Key: "URL"}}},
		}
		if includeMail {
			api.Providers = append(api.Providers, &ir.RuntimeProvider{
				Name: "mail-relay", Implements: ir.RuntimeChannel, ChannelKind: "email", Package: "@example/mail-relay", Operations: []string{"send", "health"}, Config: []ir.ProviderConfigKey{{Key: "URL"}},
			})
		}
		api.Config.Fields = append(api.Config.Fields,
			stack.ConfigField{Name: "MAIL"},
			stack.ConfigField{Name: "MAIL_URL"},
		)
		api.Features = features
		return s, services
	}

	emailFeature := []ir.RuntimeFeatureUse{{Feature: "email confirmation", Interface: ir.RuntimeChannel, ChannelKind: "email"}}
	notifFeature := []ir.RuntimeFeatureUse{{Feature: "notifications", Interface: ir.RuntimeChannel}}

	// SMS-only provider configured with email confirmation -> REFUSED, and when
	// mail-relay is declared on the API the hint lists only mail-relay (not sms-relay).
	s, services := build(emailFeature, true, map[string]ir.EnvValue{"SMS": literal("sms-relay"), "SMS_URL": literal("http://sms.test")})
	_, errs := resolve(t, assemble(t), s, services, "Staging")
	mustFail(t, errs, stack.CodeNoProvider,
		"uses email confirmation, which needs a ChannelAdapter of kind email, and the environment configures none",
		"set MAIL or SMS to one of mail-relay in its env",
	)
	for _, e := range errs.List {
		if strings.Contains(e.Message, "sms-relay") {
			t.Errorf("fix hint listed non-email provider sms-relay: %s", e.Message)
		}
	}

	// SMS-only provider and NO email provider declared on the API -> REFUSED
	// with instruction to declare a channel provider with "channelKind": "email".
	s, services = build(emailFeature, false, map[string]ir.EnvValue{"SMS": literal("sms-relay"), "SMS_URL": literal("http://sms.test")})
	_, errs = resolve(t, assemble(t), s, services, "Staging")
	mustFail(t, errs, stack.CodeNoProvider,
		"uses email confirmation, which needs a ChannelAdapter of kind email, and the environment configures none",
		`declare a channel provider with "channelKind": "email"`,
	)

	// Channel provider with NO channelKind -> REFUSED for email confirmation.
	s, services = build(emailFeature, false, map[string]ir.EnvValue{"SMS": literal("untyped-relay"), "SMS_URL": literal("http://relay.test")})
	_, errs = resolve(t, assemble(t), s, services, "Staging")
	mustFail(t, errs, stack.CodeNoProvider,
		"uses email confirmation, which needs a ChannelAdapter of kind email, and the environment configures none",
	)

	// Email channel provider configured -> PASSES.
	s, services = build(emailFeature, true, map[string]ir.EnvValue{"MAIL": literal("mail-relay"), "MAIL_URL": literal("http://mail.test")})
	if got := providersOf(mustResolve(t, assemble(t), s, services, "Staging"), "shop-api"); got != "MAIL=mail-relay(channel,@example/mail-relay,shop-api)" {
		t.Errorf("Staging's shop-api with email provider uses %s", got)
	}

	// Plain notifications (no ChannelKind) with ONLY an SMS channel provider -> STILL PASSES.
	s, services = build(notifFeature, false, map[string]ir.EnvValue{"SMS": literal("sms-relay"), "SMS_URL": literal("http://sms.test")})
	if got := providersOf(mustResolve(t, assemble(t), s, services, "Staging"), "shop-api"); got != "SMS=sms-relay(channel,@example/sms-relay,shop-api)" {
		t.Errorf("Staging's shop-api with plain notifications and SMS provider uses %s", got)
	}
}

// TestAProviderSlotIsCheckedAgainstTheProvider (D159): a slot names a
// provider its API lists, of the slot's interface, by a literal, and the
// environment binds every setting the provider needs, a secret one to a
// secret field.
func TestAProviderSlotIsCheckedAgainstTheProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]ir.EnvValue
		edit func([]stack.Service)
		want string
	}{
		"an unknown provider": {
			env:  map[string]ir.EnvValue{"SMS": literal("relay-c")},
			want: `provider slot SMS of shop-api names provider "relay-c", which is none of the providers shop-api lists (relay-a, relay-b, vault)`,
		},
		"another interface": {
			env:  map[string]ir.EnvValue{"SMS": literal("vault")},
			want: "provider slot SMS of shop-api takes a channel adapter, and provider vault (@example/vault) implements credentials; the slot names one of relay-a, relay-b",
		},
		"a setting unbound": {
			env:  map[string]ir.EnvValue{"SMS": literal("relay-b"), "SMS_URL": literal("u")},
			want: "names provider relay-b, which needs setting ACCOUNT, and the environment binds no value to SMS_ACCOUNT",
		},
		"a setting the config lacks": {
			env:  map[string]ir.EnvValue{"SMS": literal("relay-a"), "SMS_URL": literal("u")},
			edit: func(services []stack.Service) { dropField(service(services, "shop-api"), "SMS_TOKEN") },
			want: "names provider relay-a, which reads setting TOKEN from config field SMS_TOKEN, and shop-api declares no such field; declare SMS_TOKEN?: Secret<string>",
		},
		"a secret held plainly": {
			env: map[string]ir.EnvValue{"SMS": literal("relay-a"), "SMS_URL": literal("u")},
			edit: func(services []stack.Service) {
				api := service(services, "shop-api")
				dropField(api, "SMS_TOKEN")
				api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SMS_TOKEN"})
			},
			want: "names provider relay-a, whose setting TOKEN is a secret, and config field SMS_TOKEN of shop-api is no secret",
		},
		"a parameter": {
			env:  map[string]ir.EnvValue{"SMS": {Parameter: "pr"}},
			want: "provider slot SMS of shop-api is bound to parameter pr; a slot takes a literal",
		},
	} {
		t.Run(name, func(t *testing.T) {
			envName := "Staging"
			if tc.env["SMS"].Parameter != "" {
				envName = "Preview"
			}
			s, services := providerShop(false, map[string]map[string]ir.EnvValue{envName: tc.env})
			if tc.edit != nil {
				tc.edit(services)
			}
			_, errs := resolve(t, assemble(t), s, services, envName)
			mustFail(t, errs, stack.CodeProvider, tc.want)
		})
	}
}

func dropField(svc *stack.Service, name string) {
	fields := svc.Config.Fields[:0]
	for _, f := range svc.Config.Fields {
		if f.Name != name {
			fields = append(fields, f)
		}
	}
	svc.Config.Fields = fields
}

// secretsOf lists the fields of the environment's secrets that start with
// prefix.
func secretsOf(env *ir.ResolvedEnvironment, prefix string) string {
	var got []string
	for _, s := range env.Secrets {
		if strings.HasPrefix(s.Field, prefix) {
			got = append(got, s.Field)
		}
	}
	return strings.Join(got, ",")
}

// TestASecretSettingIsAnEnvironmentsWhenItsProviderReadsIt (D159, #608):
// a secret setting of a slot is a secret of an environment, which `stack
// secrets set` asks for and a deploy waits on, when the provider the
// environment names in the slot reads it. An environment that leaves the
// slot unset, or names a provider with no such key, has no such secret;
// a slot's default names its provider as a literal does; and a required
// secret field stays a secret of every environment, since the config
// needs it at start.
func TestASecretSettingIsAnEnvironmentsWhenItsProviderReadsIt(t *testing.T) {
	build := func(env map[string]ir.EnvValue, edit func(*stack.Service)) (*ir.Stack, []stack.Service) {
		s, services := providerShop(false, map[string]map[string]ir.EnvValue{"Staging": env})
		api := service(services, "shop-api")
		// relay-b alone signs its requests, with a secret key.
		for _, p := range api.Providers {
			if p.Name == "relay-b" {
				p.Config = append(p.Config, ir.ProviderConfigKey{Key: "SIGNING_KEY", Secret: true})
			}
		}
		api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SMS_SIGNING_KEY", Secret: true})
		if edit != nil {
			edit(api)
		}
		return s, services
	}
	relayA := map[string]ir.EnvValue{"SMS": literal("relay-a"), "SMS_URL": literal("u")}
	relayB := map[string]ir.EnvValue{"SMS": literal("relay-b"), "SMS_URL": literal("u"), "SMS_ACCOUNT": literal("AC1")}
	for name, tc := range map[string]struct {
		env  map[string]ir.EnvValue
		edit func(*stack.Service)
		want string
	}{
		"the slot unset":           {want: ""},
		"the slot empty":           {env: map[string]ir.EnvValue{"SMS": literal("")}, want: ""},
		"a provider of one secret": {env: relayA, want: "SMS_TOKEN"},
		"a provider of two":        {env: relayB, want: "SMS_SIGNING_KEY,SMS_TOKEN"},
		"the slot's default": {
			env: map[string]ir.EnvValue{"SMS_URL": literal("u")},
			edit: func(api *stack.Service) {
				dropField(api, "SMS")
				def := "relay-a"
				api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SMS", Default: &def})
			},
			want: "SMS_TOKEN",
		},
		"a required secret": {
			edit: func(api *stack.Service) {
				dropField(api, "SMS_TOKEN")
				api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SMS_TOKEN", Secret: true, Required: true})
			},
			want: "SMS_TOKEN",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, services := build(tc.env, tc.edit)
			env := mustResolve(t, assemble(t), s, services, "Staging")
			if got := secretsOf(env, "SMS_"); got != tc.want {
				t.Errorf("Staging's secrets of slot SMS = [%s], want [%s]", got, tc.want)
			}
		})
	}
}

// TestAProviderThatCallsTheAppNeedsItsCallerKey (#744): a provider whose
// manifest lists CALLER_KEY calls the app with a key of its own, held in
// the slot's <SLOT>_CALLER_KEY, a Secret<string>, a secret of the
// environment as any secret setting is. An environment whose slot names
// such a provider is refused when the API declares no such field or
// declares it no secret; one whose provider of the slot lists no
// CALLER_KEY asks for none.
func TestAProviderThatCallsTheAppNeedsItsCallerKey(t *testing.T) {
	build := func(env map[string]ir.EnvValue, edit func(*stack.Service)) (*ir.Stack, []stack.Service) {
		s, services := providerShop(false, map[string]map[string]ir.EnvValue{"Staging": env})
		api := service(services, "shop-api")
		// relay-b calls the app, relaying its replies with its key.
		for _, p := range api.Providers {
			if p.Name == "relay-b" {
				p.Config = append(p.Config, ir.ProviderConfigKey{Key: ir.ProviderCallerKey, Secret: true})
				p.Role = []string{"messages.relay"}
			}
		}
		api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SMS_CALLER_KEY", Secret: true})
		if edit != nil {
			edit(api)
		}
		return s, services
	}
	relayA := map[string]ir.EnvValue{"SMS": literal("relay-a"), "SMS_URL": literal("u")}
	relayB := map[string]ir.EnvValue{"SMS": literal("relay-b"), "SMS_URL": literal("u"), "SMS_ACCOUNT": literal("AC1")}
	s, services := build(relayB, nil)
	if got := secretsOf(mustResolve(t, assemble(t), s, services, "Staging"), "SMS_"); got != "SMS_CALLER_KEY,SMS_TOKEN" {
		t.Errorf("Staging's secrets of slot SMS = [%s], want its caller key and its token", got)
	}
	s, services = build(relayA, nil)
	if got := secretsOf(mustResolve(t, assemble(t), s, services, "Staging"), "SMS_"); got != "SMS_TOKEN" {
		t.Errorf("a slot whose provider calls no app asks for [%s], want its token alone", got)
	}

	for name, tc := range map[string]struct {
		edit func(*stack.Service)
		want string
	}{
		"no field": {
			edit: func(api *stack.Service) { dropField(api, "SMS_CALLER_KEY") },
			want: "names provider relay-b, which reads setting CALLER_KEY (the key it calls the app with, #744) from config field SMS_CALLER_KEY, and shop-api declares no such field; declare SMS_CALLER_KEY?: Secret<string>",
		},
		"a field that is no secret": {
			edit: func(api *stack.Service) {
				dropField(api, "SMS_CALLER_KEY")
				api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "SMS_CALLER_KEY"})
			},
			want: "names provider relay-b, whose setting CALLER_KEY (the key it calls the app with, #744) is a secret, and config field SMS_CALLER_KEY of shop-api is no secret",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, services := build(relayB, tc.edit)
			_, errs := resolve(t, assemble(t), s, services, "Staging")
			mustFail(t, errs, stack.CodeProvider, tc.want)
		})
	}
}

func TestWakeChannelRefusedInChannelTrust(t *testing.T) {
	build := func(trustKinds []string) (*ir.Stack, []stack.Service) {
		s, services := providerShop(false, map[string]map[string]ir.EnvValue{
			"Staging": {"PUSH": literal("push-wake-stub")},
		})
		api := service(services, "shop-api")
		api.ProviderSlots["PUSH"] = ir.RuntimeChannel
		api.Config.Fields = append(api.Config.Fields, stack.ConfigField{Name: "PUSH"})
		api.Providers = append(api.Providers, &ir.RuntimeProvider{
			Name:        "push-wake-stub",
			Implements:  ir.RuntimeChannel,
			Package:     "@example/push-wake-stub",
			ChannelKind: "push",
			Operations:  []string{ir.ChannelOpSendWake, "health"},
		})
		service(services, "shop-db").ChannelTrustKinds = trustKinds
		return s, services
	}

	// Refused when push is listed in ChannelTrust.
	s, services := build([]string{"sms", "push"})
	_, errs := resolve(t, assemble(t), s, services, "Staging")
	mustFail(t, errs, stack.CodeProvider, `declares sendWake and cannot be listed as a reply-capable channel in ChannelTrust`)

	// Allowed when ChannelTrust only lists content channels.
	s2, services2 := build([]string{"sms", "email"})
	_ = mustResolve(t, assemble(t), s2, services2, "Staging")
}
