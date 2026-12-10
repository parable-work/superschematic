package stack

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// The runtime providers of an environment (D159). An API's @envVars class
// names its provider slots, each a config field whose value names a
// runtime provider, one of the packages its config lists. The environment
// binds each slot as it binds any field, so environment.json shows which
// provider each deployable uses, and the provider's own settings are the
// fields named after the slot (ir.ProviderConfigField), each bound as any
// other: a literal, a parameter or, for a secret, the platform's secret.
// Swapping one provider for another is a change of the slot's value and
// of the settings the new one reads.

// resolveProviders reads, for each deployable that runs code, the provider
// each slot of the APIs it serves names, checks it against the API's
// providers and the deployable's bindings, and records it on the
// deployable. It then refuses the deployables whose API uses a feature
// that needs a runtime interface no slot of the API fills (checkCoverage):
// one refusal per feature of an API, listing every deployable it holds
// for (#1130).
func (r *resolver) resolveProviders() {
	gaps := &coverageGaps{}
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		if !d.res.Kind.RunsCode() || d.res.Kind == ir.DeployableSite {
			continue
		}
		bindings := map[string]*ir.Binding{}
		for _, b := range d.res.Bindings {
			bindings[b.Field] = b
		}
		var resolved []ir.ResolvedProvider
		for _, ref := range d.res.Services {
			svc := r.services[ref.Name]
			if svc == nil || svc.Kind != ir.SchemaKindAPI {
				continue
			}
			var filled []*ir.RuntimeProvider
			for _, slot := range slices.Sorted(maps.Keys(svc.ProviderSlots)) {
				p, ok := r.slotProvider(d, svc, slot, bindings)
				if !ok {
					continue
				}
				resolved = append(resolved, ir.ResolvedProvider{Slot: slot, Interface: svc.ProviderSlots[slot], Provider: p.Name, Package: p.Package, Service: svc.Name})
				filled = append(filled, p)
			}
			gaps.check(d, svc, filled)
			r.checkWakeChannelTrust(d, svc, filled)
		}
		slices.SortFunc(resolved, func(a, b ir.ResolvedProvider) int { return strings.Compare(a.Slot, b.Slot) })
		d.res.Providers = resolved
	}
	r.checkCoverage(gaps)
}

// slotProvider returns the provider slot of svc names in deployable d's
// bindings, or false when the slot is unset or names a provider the
// environment cannot use, which it reports.
func (r *resolver) slotProvider(d *deployable, svc *Service, slot string, bindings map[string]*ir.Binding) (*ir.RuntimeProvider, bool) {
	iface := svc.ProviderSlots[slot]
	contract, _ := ir.RuntimeContractOf(iface)
	b := bindings[slot]
	if b == nil {
		return nil, false
	}
	where := fmt.Sprintf("environment %s: %s %s: provider slot %s of %s", r.envName(), d.res.Kind, d.res.Name, slot, svc.Name)
	if b.Source != ir.BindingLiteral {
		r.fail(CodeProvider, "%s is bound to %s %s; a slot takes a literal, the name of the provider the environment uses, so the build can check it (D159)", where, b.Source, b.Parameter)
		return nil, false
	}
	name, _ := b.Value.(string)
	if name == "" {
		// An empty value leaves the slot unset, as an optional field with
		// no binding does.
		return nil, false
	}
	p := providerNamed(svc.Providers, name)
	if p == nil {
		r.fail(CodeProvider, "%s names provider %q, which is none of the providers %s lists (%s) (D159)", where, name, svc.Name, providerNames(svc.Providers, ""))
		return nil, false
	}
	if p.Implements != iface {
		r.fail(CodeProvider, "%s takes a %s, and provider %s (%s) implements %s; the slot names one of %s (D159)", where, contract.Title, p.Name, p.Package, p.Implements, providerNames(svc.Providers, iface))
		return nil, false
	}
	fields := map[string]ConfigField{}
	if svc.Config != nil {
		for _, f := range svc.Config.Fields {
			fields[f.Name] = f
		}
	}
	ok := true
	for _, key := range p.Config {
		fieldName := ir.ProviderConfigField(slot, key.Key)
		f, declared := fields[fieldName]
		switch {
		case !declared && key.Optional:
		case !declared:
			r.fail(CodeProvider, "%s names provider %s, which reads setting %s from config field %s, and %s declares no such field; declare %s?: %s (D159)", where, p.Name, settingName(key), fieldName, svc.Name, fieldName, settingType(key))
			ok = false
		case f.Secret != key.Secret:
			r.fail(CodeProvider, "%s names provider %s, whose setting %s is %s, and config field %s of %s is %s (D159)", where, p.Name, settingName(key), secrecy(key.Secret), fieldName, svc.Name, secrecy(f.Secret))
			ok = false
		case !key.Optional && bindings[fieldName] == nil:
			r.fail(CodeProvider, "%s names provider %s, which needs setting %s, and the environment binds no value to %s; set it in the deployable's env, or with `stack secrets set` for a secret (D159)", where, p.Name, settingName(key), fieldName)
			ok = false
		}
	}
	return p, ok
}

// unreadProviderSetting reports whether field is a setting of a provider
// slot of an API deployable d serves, the field named after the slot and
// a key that one of the API's providers of the slot's interface reads
// (ir.ProviderConfigField), that no provider d's environment names reads:
// the slot is unset, or names a provider with no such key. Such a field
// is no secret of the environment, so `stack secrets set` does not ask for
// it and a deploy does not wait on it (D159, #608). A slot bound to a
// parameter or to no string names no provider the build can tell, and
// keeps every setting; resolveProviders refuses it.
func (r *resolver) unreadProviderSetting(d *deployable, field string) bool {
	setting := false
	for _, served := range d.res.Services {
		svc := r.services[served.Name]
		if svc == nil || svc.Kind != ir.SchemaKindAPI {
			continue
		}
		for _, slot := range slices.Sorted(maps.Keys(svc.ProviderSlots)) {
			named, known := r.slotValue(d, slot)
			for _, p := range svc.Providers {
				if p == nil || p.Implements != svc.ProviderSlots[slot] {
					continue
				}
				for _, key := range p.Config {
					if ir.ProviderConfigField(slot, key.Key) != field {
						continue
					}
					if !known || p.Name == named {
						return false
					}
					setting = true
				}
			}
		}
	}
	return setting
}

// slotValue returns the provider deployable d's environment names in
// slot, its literal or the field's default, "" when it names none, and
// false when the environment binds it to something else.
func (r *resolver) slotValue(d *deployable, slot string) (string, bool) {
	value, set := d.settings.env[slot]
	switch {
	case set && value.Parameter != "":
		return "", false
	case set && value.Peer != nil:
		return "", false
	case set:
		if value.Value == nil {
			return "", true
		}
		name, ok := value.Value.(string)
		return name, ok
	}
	if f := d.fields[slot]; f != nil && f.def != nil {
		return *f.def, true
	}
	return "", true
}

// coverageGap is a feature of an API that needs a runtime interface no
// slot a deployable of the API fills, with every such deployable, in name
// order (D159).
type coverageGap struct {
	svc         *Service
	use         ir.RuntimeFeatureUse
	deployables []*deployable
}

// coverageGaps are the gaps of an environment, in the order they were
// found.
type coverageGaps struct {
	list []*coverageGap
}

// check records each feature of API svc that needs a runtime interface
// (and, when set, a channel kind, #815) none of the slots deployable d
// fills provides: notifications with no channel adapter, email
// confirmation with no email channel adapter, agents with no sandbox,
// attachments with no file processor.
func (g *coverageGaps) check(d *deployable, svc *Service, filled []*ir.RuntimeProvider) {
	covered := func(use ir.RuntimeFeatureUse) bool {
		for _, p := range filled {
			if p != nil && p.Implements == use.Interface && (use.ChannelKind == "" || p.ChannelKind == use.ChannelKind) {
				return true
			}
		}
		return false
	}
	for _, use := range svc.Features {
		if covered(use) {
			continue
		}
		i := slices.IndexFunc(g.list, func(gap *coverageGap) bool { return gap.svc.Name == svc.Name && gap.use == use })
		if i < 0 {
			g.list = append(g.list, &coverageGap{svc: svc, use: use})
			i = len(g.list) - 1
		}
		g.list[i].deployables = append(g.list[i].deployables, d)
	}
}

// checkCoverage refuses each gap (D159): one refusal per feature of an API
// and environment, which names every deployable of the API that fills no
// slot the feature needs (#1130), and says what to set.
func (r *resolver) checkCoverage(gaps *coverageGaps) {
	for _, gap := range gaps.list {
		svc, use := gap.svc, gap.use
		contract, _ := ir.RuntimeContractOf(use.Interface)
		var slots []string
		for _, slot := range slices.Sorted(maps.Keys(svc.ProviderSlots)) {
			if svc.ProviderSlots[slot] == use.Interface {
				slots = append(slots, slot)
			}
		}
		need := contract.Title
		var fix string
		if use.ChannelKind != "" {
			need = fmt.Sprintf("ChannelAdapter of kind %s", use.ChannelKind)
			matching := providerNamesFor(svc.Providers, use.Interface, use.ChannelKind)
			switch {
			case len(slots) > 0 && len(matching) > 0:
				fix = fmt.Sprintf("set %s to one of %s in its env", strings.Join(slots, " or "), strings.Join(matching, ", "))
			case len(slots) > 0:
				fix = fmt.Sprintf("declare a channel provider with \"channelKind\": %q in its config's providers and set %s to it in its env", use.ChannelKind, strings.Join(slots, " or "))
			case len(matching) > 0:
				fix = fmt.Sprintf("declare a slot of %s with @providers on its @envVars class and set it to one of %s in its env", use.Interface, strings.Join(matching, ", "))
			default:
				fix = fmt.Sprintf("declare a slot of %s with @providers on its @envVars class, declare a channel provider with \"channelKind\": %q in its config's providers, and name it here", use.Interface, use.ChannelKind)
			}
		} else {
			fix = fmt.Sprintf("declare a slot of %s with @providers on its @envVars class, list a %s in its config's providers, and name it here", use.Interface, contract.Title)
			if len(slots) > 0 {
				fix = fmt.Sprintf("set %s to one of %s in its env", strings.Join(slots, " or "), providerNames(svc.Providers, use.Interface))
			}
		}
		runs := make([]string, 0, len(gap.deployables))
		for _, d := range gap.deployables {
			runs = append(runs, fmt.Sprintf("%s %s", d.res.Kind, d.res.Name))
		}
		r.fail(CodeNoProvider, "environment %s runs %s, whose API %s uses %s, which needs a %s, and the environment configures none: %s (D159)",
			r.envName(), listed(runs), svc.Name, use.Feature, need, fix)
	}
}

// listed joins items as prose: "a", "a and b", "a, b and c".
func listed(items []string) string {
	if len(items) < 2 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// checkWakeChannelTrust refuses an environment where a blind wake channel
// provider (sendWake, #932) sends on a channelKind that a database of svc
// lists as a reply-capable channel in @notifier("channelTrust") seed rows.
// Wakes are one-way signals; replies happen inside the authenticated app.
func (r *resolver) checkWakeChannelTrust(d *deployable, svc *Service, filled []*ir.RuntimeProvider) {
	var dbs []*Service
	seen := map[string]bool{}
	addDB := func(ref *ir.ServiceRef) {
		if ref == nil || ref.Kind != ir.SchemaKindDB || seen[ref.Name] {
			return
		}
		seen[ref.Name] = true
		if db := r.services[ref.Name]; db != nil {
			dbs = append(dbs, db)
		}
	}
	addDB(svc.AuthDB)
	for i := range svc.Dependencies {
		addDB(&svc.Dependencies[i])
	}
	for _, p := range filled {
		if !p.IsWakeChannel() || p.ChannelKind == "" {
			continue
		}
		for _, db := range dbs {
			if slices.Contains(db.ChannelTrustKinds, p.ChannelKind) {
				r.fail(CodeProvider, "environment %s: %s %s: wake channel provider %s (channelKind %q) declares sendWake and cannot be listed as a reply-capable channel in ChannelTrust of %s; remove %q from ChannelTrust seed rows (#932)",
					r.envName(), d.res.Kind, d.res.Name, p.Name, p.ChannelKind, db.Name, p.ChannelKind)
			}
		}
	}
}

// providerNamesFor lists the names of providers that implement iface and
// match channelKind when non-empty.
func providerNamesFor(providers []*ir.RuntimeProvider, iface, channelKind string) []string {
	var names []string
	for _, p := range providers {
		if p != nil && (iface == "" || p.Implements == iface) && (channelKind == "" || p.ChannelKind == channelKind) {
			names = append(names, p.Name)
		}
	}
	return names
}

// providerNamed returns the provider of providers named name, or nil.
func providerNamed(providers []*ir.RuntimeProvider, name string) *ir.RuntimeProvider {
	for _, p := range providers {
		if p != nil && p.Name == name {
			return p
		}
	}
	return nil
}

// providerNames lists the names of providers that implement iface, every
// one for an empty iface, for a message.
func providerNames(providers []*ir.RuntimeProvider, iface string) string {
	var names []string
	for _, p := range providers {
		if p != nil && (iface == "" || p.Implements == iface) {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// settingName is a provider's setting as a message names it: the reserved
// CALLER_KEY says what it is (#744).
func settingName(key ir.ProviderConfigKey) string {
	if key.Key == ir.ProviderCallerKey {
		return key.Key + " (the key it calls the app with, #744)"
	}
	return key.Key
}

func settingType(key ir.ProviderConfigKey) string {
	if key.Secret {
		return "Secret<string>"
	}
	return "string"
}

func secrecy(secret bool) string {
	if secret {
		return "a secret"
	}
	return "no secret"
}
