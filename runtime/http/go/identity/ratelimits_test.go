package identity_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
)

// TestConfigRateLimits: the config's rateLimits (#1039) reads with its
// defaults, says the limit a session route runs with, and is refused when
// it turns off what it raises. identity_parity.json's config and
// rateLimits sections hold the reading to the other runtimes'.
func TestConfigRateLimits(t *testing.T) {
	parse := func(text string) identity.Config {
		t.Helper()
		cfg, err := identity.ParseConfig([]byte(text))
		if err != nil {
			t.Fatalf("ParseConfig(%s): %v", text, err)
		}
		return cfg
	}
	plain := parse(`{}`)
	if plain.RelaxesRateLimits() || plain.RateLimit(5) != 5 || !*plain.RateLimits.Enabled || *plain.RateLimits.PerMinute != 0 {
		t.Errorf("the default config relaxes the limits: %+v", plain.RateLimits)
	}
	if off := parse(`{"rateLimits": {"enabled": false}}`); !off.RelaxesRateLimits() || off.RateLimit(5) != 0 {
		t.Errorf("enabled false leaves a limit of %d", off.RateLimit(5))
	}
	if raised := parse(`{"rateLimits": {"perMinute": 600}}`); !raised.RelaxesRateLimits() || raised.RateLimit(5) != 600 || raised.RateLimit(0) != 0 {
		t.Errorf("perMinute 600 gives %d, and a route with no limit %d", raised.RateLimit(5), raised.RateLimit(0))
	}
	if _, err := identity.ParseConfig([]byte(`{"rateLimits": {"enabled": false, "perMinute": 600}}`)); err == nil || !strings.Contains(err.Error(), "set one of them") {
		t.Errorf("a config that turns off the limits it raises: %v", err)
	}
}

// TestServiceRefusesRelaxedRateLimits: a generated Go router writes each
// route's limit into its code, so a Go server whose config raises the
// session routes' limits or turns them off does not start, where one that
// ignored the member would run with limits its config says are off
// (#1039). The default config builds a service as before.
func TestServiceRefusesRelaxedRateLimits(t *testing.T) {
	eachDatabase(t, func(t *testing.T, _ testDB, store *identity.SQLStore) {
		for _, text := range []string{`{"rateLimits": {"enabled": false}}`, `{"rateLimits": {"perMinute": 600}}`} {
			cfg, err := identity.ParseConfig([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := identity.New(store, cfg); err == nil || !strings.Contains(err.Error(), "rateLimits") {
				t.Errorf("New with %s: %v, want the refusal that names rateLimits", text, err)
			}
		}
		for _, text := range []string{`{}`, `{"rateLimits": {"enabled": true, "perMinute": 0}}`} {
			cfg, err := identity.ParseConfig([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := identity.New(store, cfg); err != nil {
				t.Errorf("New with %s: %v", text, err)
			}
		}
	})
}
