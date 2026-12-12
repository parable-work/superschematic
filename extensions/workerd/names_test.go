package workerd

import "testing"

// workerd on Kubernetes reads Secrets the cluster's operator creates under
// the kubernetes extension's names (stack-secret, each part in kebab case),
// and names its objects as that extension does: a run of capitals is one
// word, not a hyphen per letter.
func TestKebabNamesAsTheKubernetesExtensionDoes(t *testing.T) {
	for in, want := range map[string]string{
		"Orders":          "orders",
		"ShopAPIServer":   "shop-api-server",
		"OrdersAPI":       "orders-api",
		"STRIPE_KEY":      "stripe-key",
		"HTTPDigest":      "http-digest",
		"shop-api":        "shop-api",
		"payments.stripe": "payments-stripe",
		"_internal_":      "internal",
	} {
		if got := kebab(in); got != want {
			t.Errorf("kebab(%q) = %q, want %q", in, got, want)
		}
	}
	if got, want := secretK8sName("shop-payments", "STRIPE_KEY"), "shop-payments-stripe-key"; got != want {
		t.Errorf("secretK8sName = %q, want %q, the Secret the operator creates", got, want)
	}
}
