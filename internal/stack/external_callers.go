package stack

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// The callers from outside the stack (#1409; docs/stack-model.md, section
// 9.2). An edge gives a callee its caller, and only a deployable of the
// environment has edges, so a service of another stack or another cloud
// project is declared on the server it calls: its settings' externalCallers
// name the identity its credential carries and the issuer that vouches for
// it, per environment. Resolution merges them with the edges' entries into
// one callers field, which the server verifies the same way.

// applyExternalCallers merges the external callers of one settings element,
// from environment env, over those of the environments before it, caller by
// caller by name. It reports false for an element it refused.
func (r *resolver) applyExternalCallers(where, env string, d *deployable, entry *ir.DeployableSettings) bool {
	if len(entry.ExternalCallers) == 0 {
		return true
	}
	if d.res.Kind != ir.DeployableServer {
		r.fail(CodeInvalidSettings, "%s sets externalCallers on %s %s; only a server takes them", where, d.res.Kind, d.res.Name)
		return false
	}
	if err := registry.CheckExternalCallers(entry.ExternalCallers); err != nil {
		r.fail(CodeInvalidSettings, "%s %v", where, err)
		return false
	}
	s := &d.settings
	if s.externalCallers == nil {
		s.externalCallers = map[string]*ir.ExternalCaller{}
		s.callersFrom = map[string]string{}
	}
	for _, c := range entry.ExternalCallers {
		s.externalCallers[c.Name] = c
		s.callersFrom[c.Name] = env
	}
	return true
}

// externalCallers gives each external caller of server d to the API it
// calls, sorted by name: the one it names, or the only API d serves with a
// service clause. callers holds d's callers fields and their APIs. A caller
// no operation of the API admits is refused, as an edge that reaches none
// is (checkCalls).
func (r *resolver) externalCallers(d *deployable, callers map[string]string) map[string][]*ir.ResolvedExternalCaller {
	if len(d.settings.externalCallers) == 0 {
		return nil
	}
	apis := slices.Sorted(maps.Values(callers))
	out := map[string][]*ir.ResolvedExternalCaller{}
	for _, name := range slices.Sorted(maps.Keys(d.settings.externalCallers)) {
		c := d.settings.externalCallers[name]
		where := fmt.Sprintf("environment %s names external caller %s of server %s", d.settings.callersFrom[name], name, d.res.Name)
		var api string
		switch {
		case c.To != nil && !slices.Contains(apis, c.To.Name):
			r.fail(CodeInvalidSettings, "%s, to %s, which is no API of the server with an operation under @requireService or @allowService; nothing there reads a service credential", where, c.To.Name)
			continue
		case c.To != nil:
			api = c.To.Name
		case len(apis) == 0:
			r.fail(CodeInvalidSettings, "%s, but no API it serves has an operation under @requireService or @allowService; nothing there reads a service credential", where)
			continue
		case len(apis) > 1:
			r.fail(CodeInvalidSettings, "%s, which serves %d APIs with operations under @requireService or @allowService (%s); name the one it calls in to", where, len(apis), strings.Join(apis, ", "))
			continue
		default:
			api = apis[0]
		}
		resolved := &ir.ResolvedExternalCaller{Name: name, Issuer: c.Issuer, Subject: c.Subject}
		if c.Audience != "" {
			resolved.Audience = c.Audience
		}
		serves := map[string]bool{}
		for _, ref := range c.Serves {
			if !serves[ref.Name] {
				resolved.Serves = append(resolved.Serves, ref.Name)
			}
			serves[ref.Name] = true
		}
		slices.Sort(resolved.Serves)
		if !slices.ContainsFunc(r.services[api].Operations, func(op Operation) bool {
			return op.ServiceCallers != nil && lists(op.ServiceCallers, serves)
		}) {
			as := "it serves no API"
			if len(resolved.Serves) > 0 {
				as = "it serves " + strings.Join(resolved.Serves, ", ")
			}
			r.fail(CodeUnreachableEdge, "%s, but no operation of %s under @requireService or @allowService admits it: each names its callers in from, and %s; name an API of from in serves", where, api, as)
			continue
		}
		out[api] = append(out[api], resolved)
	}
	return out
}

// externalCallerEntry is the issuer that vouches for external caller c, with
// c its one caller, as callers field b of server d holds it. The audience is
// the declaration's, or the one the server's platform gives it, which c then
// holds too.
func (r *resolver) externalCallerEntry(d *deployable, b *ir.Binding, c *ir.ResolvedExternalCaller) (callerEntry, bool) {
	decl := d.settings.externalCallers[c.Name]
	from := "external caller " + c.Name
	if c.Audience == nil && d.platform.ServiceAudience != nil {
		where := fmt.Sprintf("platform %s gives server %s a service audience with", d.platform.Name, d.res.Name)
		c.Audience = r.normalize(where, d.platform.ServiceAudience(r.platformContext(d)))
		r.checkParameters(where, c.Audience)
	}
	if c.Audience == nil {
		r.fail(CodeInvalidSettings, "environment %s names external caller %s of server %s with no audience, and platform %s gives its servers none; set audience to the one its credential carries", d.settings.callersFrom[c.Name], c.Name, d.res.Name, d.platform.Name)
		return callerEntry{}, false
	}
	caller := ir.ServiceAuthCaller{Subject: c.Subject, Deployable: ir.ExternalCallerDeployable(c.Name), Serves: c.Serves}
	if len(caller.Serves) == 0 {
		// The field holds one name or more. This one is no service's, so no
		// from admits the caller by it.
		caller.Serves = []string{caller.Deployable}
	}
	var issuer ir.ServiceAuthIssuer
	if decl.Issuer == ir.GoogleIssuer {
		issuer = ir.GoogleServiceAuthIssuer(c.Audience, caller)
	} else {
		issuer = ir.ServiceAuthIssuer{
			Issuer:       decl.Issuer,
			Audience:     c.Audience,
			Algorithms:   decl.Algorithms,
			JWKSURL:      decl.JWKSURL,
			SubjectClaim: decl.SubjectClaim,
			Callers:      []ir.ServiceAuthCaller{caller},
		}
		if len(issuer.Algorithms) == 0 {
			issuer.Algorithms = []string{ir.AlgorithmRS256}
		}
	}
	value, ok := r.normalize("the callers field "+b.Field+" holds "+from+" with", issuer).(map[string]any)
	return callerEntry{from: from, issuer: value}, ok
}
