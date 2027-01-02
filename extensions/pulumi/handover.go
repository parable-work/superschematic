package pulumi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"

	ir "github.com/parable-work/superschematic/ir"
)

// A node of a member of a parameterized environment may become Inherited
// after the member was deployed, as when the member made a grant to an
// account before its parent did. The member's program then leaves the node
// out, and its state still holds it, which the engine reads as a node to
// delete. Where the parent's stack holds the same resource, the delete would
// take it from the parent. The functions here hand such a node over to the
// parent: they take it out of the member's state and leave the resource as
// it is.
//
// They do the same between the nodes of one state. A provider knows a node
// marked ByProperties (ir.Resource) by its properties alone, so a resource
// the state holds under another ID, as when two workloads each had a node
// for one grant that they now share, is that node's. One such resource of
// the state becomes the node, and the others leave the state.

// stateResource is what a hand-over reads of one resource of an exported
// state.
type stateResource struct {
	URN     string         `json:"urn"`
	Type    string         `json:"type"`
	ID      string         `json:"id"`
	Delete  bool           `json:"delete"`
	Parent  string         `json:"parent"`
	Inputs  map[string]any `json:"inputs"`
	Outputs map[string]any `json:"outputs"`
}

// handOver is what a hand-over does with one resource of a state. The zero
// value leaves it as it is.
type handOver struct {
	// leaves takes the resource out of the state.
	leaves bool

	// to is the ID of the node of this state the resource becomes, or that
	// holds it already when it leaves. It is empty when the parent's stack
	// holds it.
	to string
}

// handedOver is a resource of a state and what a hand-over does with it.
type handedOver struct {
	stateResource
	handOver
}

// parentNode is a node the parent's stack holds and the member inherits.
type parentNode struct {
	typ string

	// id is the ID the node's provider gave the resource. A component has
	// none in any stack, so its name and type decide.
	id string
}

// holds reports whether res, a resource of the node's name in the member's
// state, is the resource the parent's stack holds: one of its type and ID.
// The ID tells it from a resource the member made for itself under the same
// node, such as a grant to an account of its own before its settings named
// the parent's. That one is the member's to delete.
func (n parentNode) holds(res stateResource) bool {
	return n.typ == res.Type && n.id == res.ID
}

// parentNodes returns the nodes the member inherits that the parent's stack
// holds, by node ID: those whose `id`, or a component's `urn`, the stack
// exports (Exports). A provider is not one, since deleting it from a state
// deletes no resource.
func (p *program) parentNodes(outputs auto.OutputMap) map[string]parentNode {
	nodes := map[string]parentNode{}
	for _, res := range p.env.Resources.Resources {
		if !p.inherited[res.ID] || strings.HasPrefix(res.Type, "pulumi:") {
			continue
		}
		component := isComponentResource(res.Type)
		name := "id"
		if component {
			name = "urn"
		}
		value, _ := outputs[exportKey(ir.Output{Resource: res.ID, Name: name})].Value.(string)
		if value == "" || !known(value) {
			continue
		}
		if component {
			value = ""
		}
		nodes[res.ID] = parentNode{typ: res.Type, id: value}
	}
	return nodes
}

// handOver takes out of the state, before an `up` or a destroy that would
// delete it, each resource another owner holds: the parent's stack, for a
// node the member inherits, or another node of this state. Before an `up`,
// a resource the state holds under another ID than its node's becomes the
// node. No resource changes. A destroy deletes what the state holds whatever
// its ID, so it hands over to the parent alone.
func (p *Provisioner) handOver(ctx context.Context, r *stepRun, destroy bool) error {
	state, handed, err := r.handOvers(ctx, destroy)
	if err != nil || len(handed) == 0 {
		return err
	}
	if err := r.importState(ctx, state); err != nil {
		return fmt.Errorf("pulumi: hand over %s in the state of %s: %w", nodeList(handed), r.name, err)
	}
	inherited, moved := handed.split()
	if len(inherited) > 0 {
		p.progressf("%s no longer holds %s, which stack %s holds; the resources stay\n", r.name, nodeList(inherited), r.prog.parent)
	}
	for _, to := range moved.nodes() {
		p.progressf("%s holds %s as %s now; the resource stays\n", r.name, nodeList(moved.of(to)), to)
	}
	return nil
}

// handOvers reads the state and returns it with its hand-overs done, and
// what those are. It writes nothing. A node the member inherits that the
// parent's stack does not hold stays, as every node does when the parent
// has no stack: the member is then the only one that holds it. A parent's
// stack that cannot be read is an error when the state holds a node it may
// have to give up.
func (r *stepRun) handOvers(ctx context.Context, destroy bool) (apitype.UntypedDeployment, handedOvers, error) {
	if r.prog.parent == "" && (destroy || !r.prog.hasByProperties()) {
		return apitype.UntypedDeployment{}, nil, nil
	}
	state, err := r.export(ctx)
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	resources, err := stateResources(state.Deployment)
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	var outputs auto.OutputMap
	if r.prog.holdsInherited(resources) {
		outputs, err = r.parentOutputs(ctx)
		if err != nil && !auto.IsSelectStack404Error(err) {
			return state, nil, fmt.Errorf("pulumi: stack %s holds nodes environment %s inherits from environment %s, whose stack %s cannot be read: %w",
				r.name, r.prog.env.Environment, r.prog.env.Extends, r.prog.parent, err)
		}
	}
	values := stateValues{prog: r.prog, parameters: r.parameters, resources: resources, parent: r.parentOut}
	decided := values.inheritedHandOvers(outputs)
	if !destroy {
		maps.Copy(decided, values.movedHandOvers(decided))
	}
	edited, handed, err := takeOutOfState(state.Deployment, decided)
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: hand over nodes in the state of %s: %w", r.name, err)
	}
	state.Deployment = edited
	return state, handed, nil
}

// stateResources are the resources of an exported state, in its order.
func stateResources(deployment []byte) ([]stateResource, error) {
	var state struct {
		Resources []stateResource `json:"resources"`
	}
	if len(deployment) > 0 {
		if err := json.Unmarshal(deployment, &state); err != nil {
			return nil, err
		}
	}
	return state.Resources, nil
}

// hasByProperties reports whether the program makes a node its provider
// knows by its properties.
func (p *program) hasByProperties() bool {
	return slices.ContainsFunc(p.env.Resources.Resources, makesByProperties)
}

func makesByProperties(res *ir.Resource) bool {
	return res.ByProperties && !res.Inherited && res.ExternalStack == ""
}

// inheritedByProperties are the types of the nodes the member inherits that
// their provider knows by their properties.
func (p *program) inheritedByProperties() map[string]bool {
	types := map[string]bool{}
	for _, res := range p.env.Resources.Resources {
		if res.ByProperties && res.Inherited {
			types[res.Type] = true
		}
	}
	return types
}

// holdsInherited reports whether a state holds a resource of the name and
// type of a node the program inherits, or of the type of one its provider
// knows by its properties.
func (p *program) holdsInherited(resources []stateResource) bool {
	types := map[string]string{}
	for _, res := range p.env.Resources.Resources {
		if p.inherited[res.ID] {
			types[res.ID] = res.Type
		}
	}
	byProperties := p.inheritedByProperties()
	return slices.ContainsFunc(resources, func(res stateResource) bool {
		typ, ok := types[urnName(res.URN)]
		return (ok && typ == res.Type) || byProperties[res.Type]
	})
}

// stateValues resolves the properties of the program's nodes to what the
// state holds, to tell which of its resources is which node.
type stateValues struct {
	prog       *program
	parameters map[string]string
	resources  []stateResource
	parent     auto.OutputMap // the parent's outputs, or nil
}

// inheritedHandOvers are the resources of a member's state that the
// parent's stack holds, by their index: each under the node of its name
// (parentNodes), and, of a type the provider knows by its properties, each
// whose ID any node of the parent's has, unless it is a node the member
// still makes. The parent's stack may hold that one under another ID than
// the member inherits it by, until its next deploy.
func (v stateValues) inheritedHandOvers(outputs auto.OutputMap) map[int]handOver {
	decided := map[int]handOver{}
	nodes := v.prog.parentNodes(outputs)
	byProperties := v.prog.inheritedByProperties()
	ids := map[string]bool{}
	for key, out := range outputs {
		if id, ok := out.Value.(string); ok && strings.HasSuffix(key, ".id") && id != "" && known(id) {
			ids[id] = true
		}
	}
	for i, res := range v.resources {
		node, inherited := nodes[urnName(res.URN)]
		if (inherited && node.holds(res)) || (byProperties[res.Type] && ids[res.ID] && !v.isOwn(res)) {
			decided[i] = handOver{leaves: true}
		}
	}
	return decided
}

// movedHandOvers are the resources of the state that are a node of another
// ID (ir.Resource.ByProperties), by their index, without those decided
// already. The first becomes the node, unless the state holds the node
// under its own ID, and the others leave.
//
// A resource whose own node is in the graph with the same properties is
// that node, and stays. One whose node now has other properties, as when
// its workload takes an account of its own, would be replaced, which
// deletes it, so it is handed over as one the graph dropped is. A resource
// that is no node's is the engine's to delete.
func (v stateValues) movedHandOvers(decided map[int]handOver) map[int]handOver {
	var nodes []*ir.Resource
	for _, res := range v.prog.env.Resources.Resources {
		if makesByProperties(res) {
			nodes = append(nodes, res)
		}
	}
	held := map[string]bool{} // nodes the state holds under their own ID
	for i, res := range v.resources {
		if node := v.own(res); node != nil && !res.Delete && !decided[i].leaves {
			held[node.ID] = true
		}
	}
	moved := map[int]handOver{}
	for i, res := range v.resources {
		if decided[i].leaves || (!res.Delete && v.isOwn(res)) {
			continue
		}
		var to string
		for _, node := range nodes {
			if !v.is(res, node) {
				continue
			}
			if to == "" || (held[to] && !held[node.ID]) {
				to = node.ID
			}
		}
		if to == "" {
			continue
		}
		moved[i] = handOver{to: to, leaves: res.Delete || held[to]}
		held[to] = held[to] || !res.Delete
	}
	return moved
}

// own is the node of a resource's name and type that the program makes, or
// nil.
func (v stateValues) own(res stateResource) *ir.Resource {
	node := v.prog.env.Resources.Resource(urnName(res.URN))
	if node == nil || node.Type != res.Type || node.Inherited || node.ExternalStack != "" {
		return nil
	}
	return node
}

// isOwn reports whether a resource is the node of its name, as the program
// now makes it.
func (v stateValues) isOwn(res stateResource) bool {
	node := v.own(res)
	return node != nil && v.is(res, node)
}

// is reports whether a resource of the state has a node's type and
// properties. A property that reads what the state does not hold yet is
// none it has.
func (v stateValues) is(res stateResource, node *ir.Resource) bool {
	if res.Type != node.Type {
		return false
	}
	want, ok := v.resolve(map[string]any(node.Properties))
	if !ok {
		return false
	}
	// A number of the graph may be of another Go type than the state's.
	data, err := json.Marshal(want)
	if err != nil {
		return false
	}
	var properties map[string]any
	if err := json.Unmarshal(data, &properties); err != nil {
		return false
	}
	return reflect.DeepEqual(properties, withoutDefaults(res.Inputs))
}

// resolve replaces the references of a value with what they read, and
// reports whether it knows them all.
func (v stateValues) resolve(value any) (any, bool) {
	switch value := value.(type) {
	case ir.Output:
		return v.output(value)
	case ir.Parameter:
		param, ok := v.parameters[string(value)]
		return param, ok
	case ir.Config:
		return nil, false
	case ir.Concat:
		var out strings.Builder
		for _, part := range value {
			resolved, ok := v.resolve(part)
			text, isText := resolved.(string)
			if !ok || !isText {
				return nil, false
			}
			out.WriteString(text)
		}
		return out.String(), true
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, inner := range value {
			resolved, ok := v.resolve(inner)
			if !ok {
				return nil, false
			}
			out[key] = resolved
		}
		return out, true
	case []any:
		out := make([]any, len(value))
		for i, inner := range value {
			resolved, ok := v.resolve(inner)
			if !ok {
				return nil, false
			}
			out[i] = resolved
		}
		return out, true
	}
	return value, true
}

// output is what the state, or the parent's for an inherited node, holds
// of a node's output. A path into one is not looked up.
func (v stateValues) output(out ir.Output) (any, bool) {
	if v.prog.inherited[out.Resource] {
		value := v.parent[exportKey(out)].Value
		return value, known(value)
	}
	for _, res := range v.resources {
		if res.Delete || urnName(res.URN) != out.Resource || strings.HasPrefix(res.Type, "pulumi:") {
			continue
		}
		if out.Name == "id" {
			return res.ID, res.ID != ""
		}
		value, ok := res.Outputs[out.Name]
		return value, ok && known(value)
	}
	return nil, false
}

// withoutDefaults returns a value of a state's inputs without what the
// provider filled in: `__defaults` lists the properties of an object that
// the program left out.
func withoutDefaults(value any) any {
	switch value := value.(type) {
	case map[string]any:
		defaults, _ := value["__defaults"].([]any)
		out := make(map[string]any, len(value))
		for key, inner := range value {
			if key != "__defaults" && !slices.Contains(defaults, any(key)) {
				out[key] = withoutDefaults(inner)
			}
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, inner := range value {
			out[i] = withoutDefaults(inner)
		}
		return out
	}
	return value
}

// handedOvers are the resources of a state that are handed over.
type handedOvers []handedOver

// split returns those the parent's stack holds and those a node of this
// state does.
func (h handedOvers) split() (inherited, moved handedOvers) {
	for _, res := range h {
		if res.to == "" {
			inherited = append(inherited, res)
		} else {
			moved = append(moved, res)
		}
	}
	return inherited, moved
}

// nodes are the nodes of this state that hold the resources, sorted.
func (h handedOvers) nodes() []string {
	var out []string
	for _, res := range h {
		if res.to != "" {
			out = append(out, res.to)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// of are the resources the node `to` holds.
func (h handedOvers) of(to string) handedOvers {
	return slices.DeleteFunc(slices.Clone(h), func(res handedOver) bool { return res.to != to })
}

// planned is the action a plan reports for a step of a preview over the
// state as it is, before its hand-overs, and false when the step is not one
// the deploy takes: a delete of a resource that is handed over, or the
// create of a node that becomes one. A node that stays in the graph, and
// whose resource another holds, is made anew.
func (h handedOvers) planned(step apitype.StepEventMetadata, action string) (string, bool) {
	for _, res := range h {
		if step.Op == apitype.OpCreate && !res.leaves && step.URN == replaceURNName(res.URN, res.to) {
			return "", false
		}
		if res.URN != step.URN {
			continue
		}
		if (step.Op == apitype.OpDelete || step.Op == apitype.OpDeleteReplaced) && step.Old != nil && step.Old.ID == res.ID {
			return "", false
		}
		if !res.Delete && (action == "replace" || action == "update") {
			action = "create"
		}
	}
	return action, true
}

// takeOutOfState returns a state with its hand-overs done, decided by the
// index of each resource, and the resources handed over, in the state's
// order. A component that leaves goes with the resources it made, which the
// state keeps as its children.
//
// The CLI refuses a state with a reference to a resource it lacks, so each
// reference to one that left goes too: in `dependencies`,
// `propertyDependencies`, `replaceWith` and `deletedWith`. It names the node
// that holds the resource instead where the state lists that one earlier, as
// the CLI also requires. A child of one that is not a component becomes a
// child of its parent.
//
// The old half of an interrupted replacement has the URN of the new one and
// `"delete": true`. Each is left out or kept by its own ID, so an old half
// the member made for itself stays for the engine to delete, and it keeps
// the references of the resources that are to be deleted before it.
func takeOutOfState(deployment []byte, decided map[int]handOver) ([]byte, handedOvers, error) {
	if len(deployment) == 0 || len(decided) == 0 {
		return deployment, nil, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(deployment, &top); err != nil {
		return nil, nil, err
	}
	// The state is edited as raw JSON, so what this CLI writes and the
	// edit does not know stays as it is.
	var raws []map[string]json.RawMessage
	var resources []stateResource
	if raw := top["resources"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &raws); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal(raw, &resources); err != nil {
			return nil, nil, err
		}
	}

	var handed handedOvers
	kept := make([]map[string]json.RawMessage, 0, len(raws))
	parents := map[string]string{}  // a URN that left, and the parent its children get
	holders := map[string]string{}  // a URN that left, and that of the node that holds its resource
	components := map[string]bool{} // URNs of the components that left, and of what they made
	live := map[string]bool{}       // URNs kept that are not marked for deletion
	old := map[string]bool{}        // URNs kept that are
	for i, res := range resources {
		to := decided[i]
		part := components[res.Parent]
		if part {
			to = handOver{leaves: true}
		}
		if to != (handOver{}) {
			handed = append(handed, handedOver{res, to})
		}
		if to.to != "" {
			holders[res.URN] = replaceURNName(res.URN, to.to)
		}
		if to.leaves {
			parent := res.Parent
			if above, left := parents[parent]; left {
				parent = above
			}
			parents[res.URN] = parent
			if part || isComponentResource(res.Type) {
				components[res.URN] = true
			}
			continue
		}
		// A reference names a resource earlier in the state, so those that
		// left are known here.
		left := func(urn string) bool {
			if _, ok := parents[urn]; !ok {
				return false
			}
			return !live[urn] && (!res.Delete || !old[urn])
		}
		holder := func(urn string) string {
			if to := holders[urn]; live[to] {
				return to
			}
			return ""
		}
		if err := dropReferences(raws[i], left, holder, parents); err != nil {
			return nil, nil, fmt.Errorf("resource %s: %w", res.URN, err)
		}
		urn := res.URN
		if to.to != "" {
			urn = holders[res.URN]
			encoded, err := json.Marshal(urn)
			if err != nil {
				return nil, nil, err
			}
			raws[i]["urn"] = encoded
			// A child's parent is the node, as the references are.
			parents[res.URN] = urn
		}
		if res.Delete {
			old[urn] = true
		} else {
			live[urn] = true
		}
		kept = append(kept, raws[i])
	}
	if len(handed) == 0 {
		return deployment, nil, nil
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, nil, err
	}
	top["resources"] = encoded
	out, err := json.Marshal(top)
	if err != nil {
		return nil, nil, err
	}
	return out, handed, nil
}

// dropReferences removes from one resource of a state its references to the
// URNs that left, or has them name the one that holds the resource where
// there is one, and gives it the parent of one that was its parent. A field
// without such a reference keeps its bytes.
func dropReferences(raw map[string]json.RawMessage, left func(string) bool, holder func(string) string, parents map[string]string) error {
	without := func(urns []string) []string {
		out := []string{}
		for _, urn := range urns {
			if left(urn) {
				urn = holder(urn)
			}
			if urn != "" && !slices.Contains(out, urn) {
				out = append(out, urn)
			}
		}
		return out
	}
	set := func(field string, v any) error {
		data, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw[field] = data
		return nil
	}
	for _, field := range []string{"dependencies", "replaceWith"} {
		var urns []string
		if err := readField(raw, field, &urns); err != nil {
			return err
		}
		if !slices.ContainsFunc(urns, left) {
			continue
		}
		if err := set(field, without(urns)); err != nil {
			return err
		}
	}
	var byProperty map[string][]string
	if err := readField(raw, "propertyDependencies", &byProperty); err != nil {
		return err
	}
	changed := false
	for property, urns := range byProperty {
		if slices.ContainsFunc(urns, left) {
			byProperty[property] = without(urns)
			changed = true
		}
	}
	if changed {
		if err := set("propertyDependencies", byProperty); err != nil {
			return err
		}
	}
	for _, field := range []string{"deletedWith", "parent"} {
		var urn string
		if err := readField(raw, field, &urn); err != nil {
			return err
		}
		if urn == "" || !left(urn) {
			continue
		}
		to := holder(urn)
		if field == "parent" && to == "" {
			to = parents[urn]
		}
		if to != "" {
			if err := set(field, to); err != nil {
				return err
			}
			continue
		}
		delete(raw, field)
	}
	return nil
}

// readField reads one field of a resource into v, and leaves v as it is
// when the resource lacks the field.
func readField(raw map[string]json.RawMessage, field string, v any) error {
	data, ok := raw[field]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	return nil
}

// nodeList names the nodes of resources, each once, sorted.
func nodeList(resources handedOvers) string {
	var names []string
	for _, res := range resources {
		if name := urnName(res.URN); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func (p *Provisioner) progressf(format string, args ...any) {
	if p.Progress != nil {
		_, _ = fmt.Fprintf(p.Progress, format, args...)
	}
}
