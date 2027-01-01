package pulumi

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	ir "github.com/parable-work/superschematic/ir"
)

const (
	memberURN  = "urn:pulumi:staging::shop::"
	typeMember = "gcp:projects/iAMMember:IAMMember"
	typeBucket = "gcp:storage/bucketIAMMember:BucketIAMMember"
)

// memberNode is a grant of a role to an account, as the program makes it.
// One of ByProperties is an account's, and any other a workload's.
func memberNode(id, account string, byProperties bool) *ir.Resource {
	return &ir.Resource{ID: id, Type: typeMember, ByProperties: byProperties, Properties: map[string]any{
		"project": "acme", "role": "roles/cloudsql.client", "member": "serviceAccount:" + account,
		"condition": map[string]any{"title": "orders-db"},
	}}
}

// memberState is the same grant as a state holds it under a node's ID. The
// provider lists what it filled in, and the program did not set, in
// `__defaults`.
func memberState(id, account, fields string) string {
	return fmt.Sprintf(`{"urn": "%s%s::%s", "custom": true, "type": "%s", "id": "acme/client/%s", "inputs": {
		"__defaults": ["etag"], "etag": "x", "project": "acme", "role": "roles/cloudsql.client", "member": "serviceAccount:%s",
		"condition": {"__defaults": [], "title": "orders-db"}}%s}`, memberURN, typeMember, id, typeMember, account, account, fields)
}

func bucketNode(id string, bucket any) *ir.Resource {
	return &ir.Resource{ID: id, Type: typeBucket, ByProperties: true, Properties: map[string]any{"bucket": bucket, "role": "user"}}
}

func bucketState(id, bucket string) string {
	return fmt.Sprintf(`{"urn": "%s%s::%s", "custom": true, "type": "%s", "id": "%s/user", "inputs": {"bucket": "%s", "role": "user"}}`, memberURN, typeBucket, id, typeBucket, bucket, bucket)
}

// TestHandOversByProperties covers which resources of a state become a node
// of another ID, which leave the state because another holds them, and
// which stay for the engine, by the properties the nodes have.
func TestHandOversByProperties(t *testing.T) {
	const app, desk, pods = "app@acme", "desk@acme", "pods@acme"
	shared := memberNode("app@acme.client.db", app, true)
	old := func(res string) string { return strings.TrimSuffix(res, "}") + `, "delete": true}` }
	bucket := func(name string) string {
		return fmt.Sprintf(`{"urn": "%sgcp:storage/bucket:Bucket::files.bucket", "custom": true, "type": "gcp:storage/bucket:Bucket", "id": "b", "outputs": {"name": "%s"}}`, memberURN, name)
	}
	fileNodes := func(name any) []*ir.Resource {
		return []*ir.Resource{{ID: "files.bucket", Type: "gcp:storage/bucket:Bucket"}, bucketNode("app@acme.storage.files", name)}
	}
	filesName := ir.Output{Resource: "files.bucket", Name: "name"}
	inherited := *shared
	inherited.Inherited = true

	for _, c := range []struct {
		name    string
		nodes   []*ir.Resource
		state   []string
		params  map[string]string
		outputs auto.OutputMap
		want    []string // per resource: "stays", "leaves", or "becomes" or "left to" a node
	}{
		{
			name: "two become one", nodes: []*ir.Resource{shared},
			state: []string{memberState("api.client.db", app, ""), memberState("desk.client.db", app, "")},
			want:  []string{"becomes app@acme.client.db", "left to app@acme.client.db"},
		},
		{
			name: "the state holds the node already", nodes: []*ir.Resource{shared},
			state: []string{memberState("api.client.db", app, ""), memberState("app@acme.client.db", app, "")},
			want:  []string{"left to app@acme.client.db", "stays"},
		},
		{
			name: "an account no node grants", nodes: []*ir.Resource{shared},
			state: []string{memberState("api.client.db", desk, ""), memberState("desk.client.db", desk, "")},
			want:  []string{"stays", "stays"},
		},
		{
			name: "a workload that moves to an account of its own", nodes: []*ir.Resource{shared, memberNode("desk@acme.client.db", desk, true)},
			state: []string{memberState("api.client.db", app, ""), memberState("desk.client.db", app, "")},
			want:  []string{"becomes app@acme.client.db", "left to app@acme.client.db"},
		},
		{
			name: "two accounts that were one each", nodes: []*ir.Resource{shared, memberNode("desk@acme.client.db", desk, true)},
			state: []string{memberState("api.client.db", desk, ""), memberState("desk.client.db", app, "")},
			want:  []string{"becomes desk@acme.client.db", "becomes app@acme.client.db"},
		},
		{
			name: "a node of the graph that is another grant now", nodes: []*ir.Resource{shared, memberNode("desk.client.db", pods, false)},
			state: []string{memberState("desk.client.db", app, "")},
			want:  []string{"becomes app@acme.client.db"},
		},
		{
			name: "a node of the graph that is still its own", nodes: []*ir.Resource{shared, memberNode("desk.client.db", desk, false)},
			state: []string{memberState("desk.client.db", desk, "")},
			want:  []string{"stays"},
		},
		{
			name: "two nodes of one resource, both held", nodes: []*ir.Resource{shared, memberNode("app@acme.client.other", app, true)},
			state: []string{memberState("app@acme.client.db", app, ""), memberState("app@acme.client.other", app, "")},
			want:  []string{"stays", "stays"},
		},
		{
			name: "two nodes of one resource, neither held", nodes: []*ir.Resource{shared, memberNode("app@acme.client.other", app, true)},
			state: []string{memberState("api.client.db", app, ""), memberState("desk.client.db", app, "")},
			want:  []string{"becomes app@acme.client.db", "becomes app@acme.client.other"},
		},
		{
			name: "the old half of an interrupted replacement", nodes: []*ir.Resource{shared},
			state: []string{old(memberState("api.client.db", app, "")), old(memberState("app@acme.client.db", app, "")), old(memberState("desk.client.db", desk, ""))},
			want:  []string{"left to app@acme.client.db", "left to app@acme.client.db", "stays"},
		},
		{
			name: "no node known by its properties", nodes: []*ir.Resource{memberNode("other.client.db", app, false)},
			state: []string{memberState("api.client.db", app, "")},
			want:  []string{"stays"},
		},
		{
			name: "an output the state holds", nodes: fileNodes(filesName),
			state: []string{bucket("acme-files"), bucketState("api.storage.files", "acme-files"), bucketState("api.storage.logs", "acme-logs")},
			want:  []string{"stays", "becomes app@acme.storage.files", "stays"},
		},
		{
			name: "an output the state does not hold", nodes: fileNodes(filesName),
			state: []string{bucketState("api.storage.files", "acme-files")},
			want:  []string{"stays"},
		},
		{
			name: "a parameter's value", nodes: []*ir.Resource{bucketNode("app@acme.storage.files", ir.Concat{"files-", ir.Parameter("pr")})},
			state:  []string{bucketState("api.storage.files", "files-7"), bucketState("desk.storage.files", "files-8")},
			params: map[string]string{"pr": "7"},
			want:   []string{"becomes app@acme.storage.files", "stays"},
		},
		{
			name: "a node the parent's stack holds under its ID", nodes: []*ir.Resource{&inherited},
			state:   []string{memberState("api.client.db", app, ""), memberState("desk.client.db", desk, "")},
			outputs: auto.OutputMap{"app@acme.client.db.id": {Value: "acme/client/app@acme"}},
			want:    []string{"leaves", "stays"},
		},
		{
			name: "a node the parent's stack holds under another", nodes: []*ir.Resource{&inherited},
			state:   []string{memberState("api.client.db", app, "")},
			outputs: auto.OutputMap{"api.client.db.id": {Value: "acme/client/app@acme"}},
			want:    []string{"leaves"},
		},
		{
			name: "a node the parent's stack does not hold", nodes: []*ir.Resource{&inherited},
			state:   []string{memberState("api.client.db", app, "")},
			outputs: auto.OutputMap{"app@acme.client.db.id": {Value: "acme/client/pods@acme"}, "api.name": {Value: "acme/client/app@acme"}},
			want:    []string{"stays"},
		},
		{
			name: "a node the member makes beside its parent", nodes: []*ir.Resource{&inherited, memberNode("desk.client.db", desk, false)},
			state:   []string{memberState("desk.client.db", desk, "")},
			outputs: auto.OutputMap{"desk.client.db.id": {Value: "acme/client/desk@acme"}},
			want:    []string{"stays"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := &ir.ResolvedEnvironment{Stack: "Shop", Environment: "Staging", Resources: &ir.ResourceGraph{Resources: c.nodes}}
			if c.params != nil {
				env.Parameters = []string{"pr"}
			}
			if c.outputs != nil {
				env.Extends = "Shared"
			}
			prog, err := newProgram(env, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			resources, err := stateResources([]byte(`{"resources": [` + strings.Join(c.state, ",") + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			values := stateValues{prog: prog, parameters: c.params, resources: resources, parent: c.outputs}
			decided := values.inheritedHandOvers(c.outputs)
			for i, to := range values.movedHandOvers(decided) {
				if _, twice := decided[i]; twice {
					t.Errorf("%s is handed over twice", resources[i].URN)
				}
				decided[i] = to
			}
			var got []string
			for i := range resources {
				switch to := decided[i]; {
				case to == handOver{}:
					got = append(got, "stays")
				case to.to == "":
					got = append(got, "leaves")
				case to.leaves:
					got = append(got, "left to "+to.to)
				default:
					got = append(got, "becomes "+to.to)
				}
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("the state's resources: %q, want %q", got, c.want)
			}
		})
	}
}

// TestMoveInState covers the state edit for resources that become a node of
// another ID: the node's URN, and each reference to what it took over.
func TestMoveInState(t *testing.T) {
	const (
		typeRun = "gcp:cloudrunv2/service:Service"
		api     = memberURN + typeMember + "::api.client.db"
		desk    = memberURN + typeMember + "::desk.client.db"
		node    = memberURN + typeMember + "::app@acme.client.db"
		run     = memberURN + typeRun + "::api.service"
		child   = memberURN + typeMember + "$" + typeRun + "::api.child"
	)
	grant := func(urn string) string {
		return `{"urn": "` + urn + `", "custom": true, "id": "acme/client/app", "type": "` + typeMember + `", "n": 12345678901234567890}`
	}
	service := func(urn, fields string) string {
		return `{"urn": "` + urn + `", "custom": true, "id": "s", "type": "` + typeRun + `"` + fields + `}`
	}
	const to = "app@acme.client.db"
	for _, c := range []struct {
		name    string
		state   []string
		decided map[int]handOver
		want    []string
	}{
		{
			name: "every kind of reference names the node, once",
			state: []string{grant(api), grant(desk), service(run, `, "dependencies": ["`+api+`", "`+desk+`"], "propertyDependencies": {"a": ["`+desk+`"], "b": ["`+api+`", "`+desk+`"]}, "deletedWith": "`+desk+`", "replaceWith": ["`+api+`"]`),
				service(child, `, "parent": "`+api+`"`)},
			decided: map[int]handOver{0: {to: to}, 1: {to: to, leaves: true}},
			want: []string{grant(node), service(run, `, "dependencies": ["`+node+`"], "propertyDependencies": {"a": ["`+node+`"], "b": ["`+node+`"]}, "deletedWith": "`+node+`", "replaceWith": ["`+node+`"]`),
				service(child, `, "parent": "`+node+`"`)},
		},
		{
			name:    "a reference earlier than the node goes",
			state:   []string{grant(api), service(run, `, "dependencies": ["`+api+`"], "deletedWith": "`+api+`"`), grant(node), service(child, `, "dependencies": ["`+api+`", "`+node+`"]`)},
			decided: map[int]handOver{0: {to: to, leaves: true}},
			want:    []string{service(run, `, "dependencies": []`), grant(node), service(child, `, "dependencies": ["`+node+`"]`)},
		},
		{
			name:    "an old half leaves and the node stays",
			state:   []string{grant(node), strings.TrimSuffix(grant(api), "}") + `, "delete": true}`, service(run, `, "dependencies": ["`+node+`"]`)},
			decided: map[int]handOver{1: {to: to, leaves: true}},
			want:    []string{grant(node), service(run, `, "dependencies": ["`+node+`"]`)},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			compact := func(data string) string {
				var v any
				dec := json.NewDecoder(strings.NewReader(data))
				dec.UseNumber()
				if err := dec.Decode(&v); err != nil {
					t.Fatalf("%v in %s", err, data)
				}
				out, err := json.MarshalIndent(v, "", " ")
				if err != nil {
					t.Fatal(err)
				}
				return string(out)
			}
			wrap := func(resources []string) string {
				return `{"manifest": {"magic": "m"}, "resources": [` + strings.Join(resources, ",") + `]}`
			}
			out, handed, err := takeOutOfState([]byte(wrap(c.state)), c.decided)
			if err != nil {
				t.Fatal(err)
			}
			if len(handed) != len(c.decided) {
				t.Errorf("handed over %d resources, want %d", len(handed), len(c.decided))
			}
			if got, want := compact(string(out)), compact(wrap(c.want)); got != want {
				t.Errorf("state:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TestPlannedHandOvers covers what a plan says of the steps a preview takes
// over a state whose hand-overs are not done yet.
func TestPlannedHandOvers(t *testing.T) {
	res := func(name, id string) stateResource {
		return stateResource{URN: memberURN + typeMember + "::" + name, Type: typeMember, ID: id}
	}
	handed := handedOvers{
		{res("api.client.db", "app"), handOver{to: "app@acme.client.db"}},
		{res("desk.client.db", "app"), handOver{to: "app@acme.client.db", leaves: true}},
		{res("job.client.db", "shared"), handOver{leaves: true}},
	}
	for _, c := range []struct {
		op       apitype.OpType
		node, id string
		want     string // empty when the plan leaves the step out
	}{
		{apitype.OpDelete, "api.client.db", "app", ""},
		{apitype.OpDelete, "desk.client.db", "app", ""},
		{apitype.OpDelete, "job.client.db", "shared", ""},
		{apitype.OpDelete, "job.client.db", "own", "delete"},
		{apitype.OpDelete, "other.client.db", "app", "delete"},
		{apitype.OpCreate, "app@acme.client.db", "", ""},
		{apitype.OpCreate, "other.client.db", "", "create"},
		{apitype.OpDeleteReplaced, "desk.client.db", "app", ""},
		{apitype.OpCreateReplacement, "desk.client.db", "app", "create"},
		{apitype.OpReplace, "desk.client.db", "app", "create"},
		{apitype.OpReplace, "other.client.db", "app", "replace"},
	} {
		action, _ := plannedAction(c.op)
		step := apitype.StepEventMetadata{Op: c.op, URN: memberURN + typeMember + "::" + c.node}
		if c.id != "" {
			step.Old = &apitype.StepEventStateMetadata{ID: c.id}
		}
		got, ok := handed.planned(step, action)
		if !ok {
			got = ""
		}
		if got != c.want {
			t.Errorf("%s of %s (%s): %q, want %q", c.op, c.node, c.id, got, c.want)
		}
	}
}
