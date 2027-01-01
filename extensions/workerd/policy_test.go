package workerd_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/kubernetes"
	"github.com/parable-work/superschematic/extensions/workerd"
	ir "github.com/parable-work/superschematic/ir"
)

func TestWorkerdClusterTrafficAlwaysPrivate(t *testing.T) {
	target, _ := newRegistry(t).Target(workerd.Target)
	for _, rule := range target.Policies {
		if rule.Name != workerd.PolicyPublicOnlyIfExposed {
			continue
		}
		d := &ir.ResolvedDeployable{Name: "api", Exposed: true}
		res := &ir.Resource{ID: "api.cluster-netpol", Type: kubernetes.TypeNetworkPolicy, Owners: []string{"api"},
			Properties: map[string]any{"spec": map[string]any{"ingress": []any{map[string]any{"from": []any{}}}}}}
		env := &ir.ResolvedEnvironment{Deployables: []*ir.ResolvedDeployable{d}, Resources: &ir.ResourceGraph{Resources: []*ir.Resource{res}}}
		if got := rule.Check(env); len(got) != 1 || !strings.Contains(got[0], "internal workerd cluster port") {
			t.Fatalf("peerless cluster ingress: %v", got)
		}
		res.ID = "api.http"
		if got := rule.Check(env); len(got) != 0 {
			t.Fatalf("public HTTP ingress: %v", got)
		}
		d.Exposed = false
		d.Kind = ir.DeployableSite
		if got := rule.Check(env); len(got) != 0 {
			t.Fatalf("public site ingress: %v", got)
		}
		return
	}
	t.Fatal("missing exposure policy")
}
