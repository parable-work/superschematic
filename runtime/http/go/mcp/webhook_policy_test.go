package mcp_test

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
)

type webhookPolicyCase struct {
	AllowHosts             []string `json:"allowHosts"`
	AllowCIDRs             []string `json:"allowCidrs"`
	AllowHTTP              bool     `json:"allowHttp"`
	AllowInsecureLocalhost bool     `json:"allowInsecureLocalhost"`
}

type webhookPolicyParity struct {
	Reasons  []string                     `json:"reasons"`
	Policies map[string]webhookPolicyCase `json:"policies"`
	URLs     []struct {
		Policy string  `json:"policy"`
		URL    string  `json:"url"`
		Want   *string `json:"want"`
	} `json:"urls"`
	Addresses []struct {
		Policy  string  `json:"policy"`
		Host    string  `json:"host"`
		Address string  `json:"address"`
		Want    *string `json:"want"`
	} `json:"addresses"`
	Env []struct {
		Name  string            `json:"name"`
		Env   map[string]string `json:"env"`
		Error string            `json:"error"`
		Want  *struct {
			AllowHosts []string `json:"allowHosts"`
			AllowCIDRs int      `json:"allowCidrs"`
			AllowHTTP  bool     `json:"allowHttp"`
		} `json:"want"`
	} `json:"env"`
}

func readWebhookPolicyParity(t *testing.T) webhookPolicyParity {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "mcp_webhook_policy_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var corpus webhookPolicyParity
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	return corpus
}

func (c webhookPolicyCase) policy(t *testing.T) mcp.WebhookPolicy {
	t.Helper()
	p := mcp.WebhookPolicy{AllowHosts: c.AllowHosts, AllowHTTP: c.AllowHTTP, AllowInsecureLocalhost: c.AllowInsecureLocalhost}
	for _, text := range c.AllowCIDRs {
		p.AllowCIDRs = append(p.AllowCIDRs, netip.MustParsePrefix(text))
	}
	return p
}

func reasonOf(t *testing.T, err error) *string {
	t.Helper()
	if err == nil {
		return nil
	}
	var refusal *mcp.WebhookRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("error %v is no WebhookRefusal", err)
	}
	return &refusal.Reason
}

func show(reason *string) string {
	if reason == nil {
		return "allowed"
	}
	return *reason
}

func TestWebhookPolicyParity(t *testing.T) {
	corpus := readWebhookPolicyParity(t)
	reasons := map[string]bool{}
	for _, r := range corpus.Reasons {
		reasons[r] = true
	}
	for _, r := range []string{
		mcp.WebhookRefusedInvalidURL, mcp.WebhookRefusedCredentials, mcp.WebhookRefusedHTTPSRequired,
		mcp.WebhookRefusedMetadata, mcp.WebhookRefusedLinkLocal, mcp.WebhookRefusedLoopback,
		mcp.WebhookRefusedPrivate, mcp.WebhookRefusedCGNAT, mcp.WebhookRefusedMulticast,
		mcp.WebhookRefusedUnspecified, mcp.WebhookRefusedReserved, mcp.WebhookRefusedLocalName,
		mcp.WebhookRefusedUnresolved,
	} {
		if !reasons[r] {
			t.Errorf("reason %q is not in the corpus's reasons", r)
		}
	}
	for _, tc := range corpus.URLs {
		_, err := corpus.Policies[tc.Policy].policy(t).CheckURL(tc.URL)
		if got := reasonOf(t, err); show(got) != show(tc.Want) {
			t.Errorf("%s under %s: got %s, want %s (%v)", tc.URL, tc.Policy, show(got), show(tc.Want), err)
		}
	}
	for _, tc := range corpus.Addresses {
		err := corpus.Policies[tc.Policy].policy(t).CheckAddress(tc.Host, netip.MustParseAddr(tc.Address))
		if got := reasonOf(t, err); show(got) != show(tc.Want) {
			t.Errorf("%s at %s under %s: got %s, want %s (%v)", tc.Host, tc.Address, tc.Policy, show(got), show(tc.Want), err)
		}
	}
	for _, tc := range corpus.Env {
		policy, err := mcp.ParseWebhookPolicy(func(name string) (string, bool) {
			v, ok := tc.Env[name]
			return v, ok
		})
		if tc.Want == nil {
			if err == nil || !strings.Contains(err.Error(), tc.Error) {
				t.Errorf("%s: got %v, want an error naming %s", tc.Name, err, tc.Error)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.Name, err)
			continue
		}
		hosts := policy.AllowHosts
		if hosts == nil {
			hosts = []string{}
		}
		if strings.Join(hosts, ",") != strings.Join(tc.Want.AllowHosts, ",") || len(policy.AllowCIDRs) != tc.Want.AllowCIDRs || policy.AllowHTTP != tc.Want.AllowHTTP {
			t.Errorf("%s: got %+v, want %+v", tc.Name, policy, *tc.Want)
		}
	}
}

func TestValidateWebhookCallbackURLKeepsTheLocalhostFlag(t *testing.T) {
	for _, raw := range []string{"http://localhost:8080/hook", "http://127.0.0.1/x", "https://[::1]/x"} {
		if _, err := mcp.ValidateWebhookCallbackURL(raw, true); err != nil {
			t.Errorf("%s with the flag: %v", raw, err)
		}
		_, err := mcp.ValidateWebhookCallbackURL(raw, false)
		var eventErr *mcp.EventError
		if !errors.As(err, &eventErr) || eventErr.Code != -32602 {
			t.Errorf("%s without the flag: got %v, want invalid params", raw, err)
		}
	}
}

func TestWebhookControlRefusesARebind(t *testing.T) {
	control := mcp.WebhookPolicy{}.Control("rebind.example.com")
	err := control("tcp4", "10.0.0.7:443", nil)
	if got := reasonOf(t, err); show(got) != mcp.WebhookRefusedPrivate {
		t.Fatalf("got %v, want private", err)
	}
	if err := control("tcp6", "[2606:4700::1111]:443", nil); err != nil {
		t.Fatalf("a public address: %v", err)
	}
}

// The client dials localhost, which resolves to a loopback address, as a
// name that passed the URL check and then rebinds would: the dial is
// refused unless the policy allows the address.
func TestWebhookHTTPClientChecksTheAddressItDials(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	target := "http://localhost:" + port + "/hook"

	resp, err := mcp.NewWebhookHTTPClient(mcp.WebhookPolicy{}, 5*time.Second).Post(target, "application/json", strings.NewReader("{}"))
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("the default policy reached a loopback address")
	}
	if got := reasonOf(t, err); show(got) != mcp.WebhookRefusedLoopback {
		t.Fatalf("got %v, want loopback", err)
	}

	for _, policy := range []mcp.WebhookPolicy{
		{AllowInsecureLocalhost: true},
		{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}},
	} {
		resp, err := mcp.NewWebhookHTTPClient(policy, 5*time.Second).Post(target, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("%+v: %v", policy, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%+v: status %d", policy, resp.StatusCode)
		}
	}
}

func TestWebhookHTTPClientFollowsNoRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Redirect(w, &http.Request{}, "http://169.254.169.254/latest/meta-data/", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	resp, err := mcp.NewWebhookHTTPClient(mcp.WebhookPolicy{AllowInsecureLocalhost: true}, 5*time.Second).Post(server.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status %d, want the redirect itself", resp.StatusCode)
	}
}
