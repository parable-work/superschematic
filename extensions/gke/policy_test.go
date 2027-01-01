package gke_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/gke"
	"github.com/parable-work/superschematic/extensions/kubernetes"
	ir "github.com/parable-work/superschematic/ir"
)

func TestGKEPublicOnlyIfExposed(t *testing.T) {
	target, _ := assembleGKE(t).Target(gke.Target)
	var check func(*ir.ResolvedEnvironment) []string
	for _, rule := range target.Policies {
		if rule.Name == gke.PolicyPublicOnlyIfExposed {
			check = rule.Check
		}
	}
	if check == nil {
		t.Fatal("missing exposure policy")
	}
	for _, tc := range []struct {
		name, kind string
		props      map[string]any
		want       string
	}{
		{"node port", kubernetes.TypeService, map[string]any{"spec": map[string]any{"type": "NodePort"}}, "NodePort"},
		{"load balancer", kubernetes.TypeService, map[string]any{"spec": map[string]any{"type": "LoadBalancer"}}, "LoadBalancer"},
		{"external IPs", kubernetes.TypeService, map[string]any{"spec": map[string]any{"externalIPs": []any{"192.0.2.1"}}}, "external IPs"},
		{"ingress", kubernetes.TypeNetworkPolicy, map[string]any{"spec": map[string]any{"ingress": []any{map[string]any{}}}}, "every peer"},
		{"route", gke.TypeHTTPRoute, nil, "HTTPRoute"},
		{"grouped route", gke.TypeConfigGroup, map[string]any{"objs": []any{map[string]any{"kind": "HTTPRoute"}}}, "HTTPRoute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &ir.ResolvedDeployable{Name: "api"}
			res := &ir.Resource{ID: "api.rule", Type: tc.kind, Owners: []string{"api"}, Properties: tc.props}
			env := &ir.ResolvedEnvironment{Deployables: []*ir.ResolvedDeployable{d}, Resources: &ir.ResourceGraph{Resources: []*ir.Resource{res}}}
			if got := check(env); len(got) != 1 || !strings.Contains(got[0], tc.want) {
				t.Fatalf("private workload: got %v, want %q", got, tc.want)
			}
			d.Exposed = true
			if got := check(env); len(got) != 0 {
				t.Fatalf("exposed workload: %v", got)
			}
		})
	}
}
