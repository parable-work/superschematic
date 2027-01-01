package pulumi

import (
	"context"
	"encoding/json"
	"fmt"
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

// stateResource is what a hand-over reads of one resource of an exported
// state.
type stateResource struct {
	URN    string `json:"urn"`
	Type   string `json:"type"`
	ID     string `json:"id"`
	Delete bool   `json:"delete"`
	Parent string `json:"parent"`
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

// handOver takes the nodes the member inherits, and its state still holds
// as its own, out of the state before an `up` or a destroy, which would
// delete them for the parent too.
func (p *Provisioner) handOver(ctx context.Context, r *run) error {
	state, taken, err := r.withoutInherited(ctx)
	if err != nil || len(taken) == 0 {
		return err
	}
	if err := r.stack.Import(ctx, state); err != nil {
		return fmt.Errorf("pulumi: take the nodes environment %s inherits out of the state of %s: %w", r.prog.env.Environment, r.name, err)
	}
	p.progressf("%s no longer holds %s, which stack %s holds; the resources stay\n", r.name, nodeList(taken), r.prog.parent)
	return nil
}

// withoutInherited reads the member's state and returns it without the
// nodes the member inherits that the parent's stack holds, and the
// resources it left out. It writes nothing. A node the parent's stack does
// not hold stays, as every node does when the parent has no stack: the
// member is then the only one that holds it. A parent's stack that cannot
// be read is an error when the state holds a node it may have to give up.
func (r *run) withoutInherited(ctx context.Context) (apitype.UntypedDeployment, []stateResource, error) {
	if r.prog.parent == "" {
		return apitype.UntypedDeployment{}, nil, nil
	}
	state, err := r.stack.Export(ctx)
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	held, err := r.prog.holdsInherited(state.Deployment)
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: read the state of %s: %w", r.name, err)
	}
	if !held {
		return state, nil, nil
	}
	outputs, err := r.parentOutputs(ctx)
	if auto.IsSelectStack404Error(err) {
		return state, nil, nil
	}
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: stack %s holds nodes environment %s inherits from environment %s, whose stack %s cannot be read: %w",
			r.name, r.prog.env.Environment, r.prog.env.Extends, r.prog.parent, err)
	}
	edited, taken, err := takeOutOfState(state.Deployment, r.prog.parentNodes(outputs))
	if err != nil {
		return state, nil, fmt.Errorf("pulumi: take the nodes environment %s inherits out of the state of %s: %w", r.prog.env.Environment, r.name, err)
	}
	state.Deployment = edited
	return state, taken, nil
}

// handsOver reports whether a step of a preview deletes one of the
// resources taken out of the state.
func handsOver(step apitype.StepEventMetadata, taken []stateResource) bool {
	if step.Old == nil || (step.Op != apitype.OpDelete && step.Op != apitype.OpDeleteReplaced) {
		return false
	}
	return slices.ContainsFunc(taken, func(res stateResource) bool {
		return res.URN == step.URN && res.ID == step.Old.ID
	})
}

// holdsInherited reports whether a state holds a resource of the name and
// type of a node the program inherits.
func (p *program) holdsInherited(deployment []byte) (bool, error) {
	types := map[string]string{}
	for _, res := range p.env.Resources.Resources {
		if p.inherited[res.ID] {
			types[res.ID] = res.Type
		}
	}
	var state struct {
		Resources []stateResource `json:"resources"`
	}
	if len(deployment) > 0 {
		if err := json.Unmarshal(deployment, &state); err != nil {
			return false, err
		}
	}
	return slices.ContainsFunc(state.Resources, func(res stateResource) bool {
		typ, ok := types[urnName(res.URN)]
		return ok && typ == res.Type
	}), nil
}

// takeOutOfState returns a state without the resources that nodes, the
// parent's by node ID, hold too, and the resources it left out, in the
// state's order. A component goes with the resources it made, which the
// state keeps as its children.
//
// The CLI refuses a state with a reference to a resource it lacks, so each
// reference to one that left goes too: in `dependencies`,
// `propertyDependencies`, `replaceWith` and `deletedWith`. A child of one
// that is not a component becomes a child of its parent.
//
// The old half of an interrupted replacement has the URN of the new one and
// `"delete": true`. Each is left out or kept by its own ID, so an old half
// the member made for itself stays for the engine to delete, and it keeps
// the references of the resources that are to be deleted before it.
func takeOutOfState(deployment []byte, nodes map[string]parentNode) ([]byte, []stateResource, error) {
	if len(deployment) == 0 || len(nodes) == 0 {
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

	var taken []stateResource
	kept := make([]map[string]json.RawMessage, 0, len(raws))
	parents := map[string]string{}  // a URN that left, and the parent its children get
	components := map[string]bool{} // URNs of the components that left, and of what they made
	live := map[string]bool{}       // URNs kept that are not marked for deletion
	old := map[string]bool{}        // URNs kept that are
	for i, res := range resources {
		node, inherited := nodes[urnName(res.URN)]
		part := components[res.Parent]
		if part || (inherited && node.holds(res)) {
			taken = append(taken, res)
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
		if err := dropReferences(raws[i], left, parents); err != nil {
			return nil, nil, fmt.Errorf("resource %s: %w", res.URN, err)
		}
		if res.Delete {
			old[res.URN] = true
		} else {
			live[res.URN] = true
		}
		kept = append(kept, raws[i])
	}
	if len(taken) == 0 {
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
	return out, taken, nil
}

// dropReferences removes from one resource of a state its references to the
// URNs that left, and gives it the parent of one that was its parent. A
// field without such a reference keeps its bytes.
func dropReferences(raw map[string]json.RawMessage, left func(string) bool, parents map[string]string) error {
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
		if err := set(field, slices.DeleteFunc(urns, left)); err != nil {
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
			byProperty[property] = slices.DeleteFunc(urns, left)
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
		if field == "parent" && parents[urn] != "" {
			if err := set(field, parents[urn]); err != nil {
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

// nodeList names the nodes of resources, each once.
func nodeList(resources []stateResource) string {
	var names []string
	for _, res := range resources {
		if name := urnName(res.URN); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

func (p *Provisioner) progressf(format string, args ...any) {
	if p.Progress != nil {
		_, _ = fmt.Fprintf(p.Progress, format, args...)
	}
}
