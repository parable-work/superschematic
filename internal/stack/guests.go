package stack

import (
	"fmt"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// resolveGuests records the environment's guest providers (D63, issue
// #643): each provider other than the target's own that a settings
// platform places a deployable on, the registered target whose provider
// it is, and the credentials its platforms name for a run. A target with
// no provider of its own (registry.Registry.TargetProvider) has no guests.
//
// A credential names a secret and the environment variable the provider
// reads it from. One secret is one variable: two credentials that name a
// secret twice name the same variable, and no variable is read from two
// secrets, the DNS platform's and the networks' among them, since a run
// sets one variable from one secret.
func (r *resolver) resolveGuests(out *ir.ResolvedEnvironment) {
	home := r.reg.TargetProvider(r.target)
	if home == "" {
		return
	}
	guests := map[string]*ir.GuestProvider{}
	creds := map[string]map[string]*ir.PlatformCredential{}
	envs := map[string]string{}
	if out.DNS != nil {
		for _, c := range out.DNS.Credentials {
			if c != nil {
				envs[c.Env] = c.Secret
			}
		}
	}
	for _, net := range out.Networks {
		if net == nil {
			continue
		}
		for _, c := range net.Credentials {
			if c != nil {
				envs[c.Env] = c.Secret
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(r.deployables)) {
		d := r.deployables[name]
		provider := d.platform.Provider
		if provider == home {
			continue
		}
		g := guests[provider]
		if g == nil {
			g = &ir.GuestProvider{Provider: provider}
			if target, ok := r.reg.ProviderTarget(provider); ok {
				g.Target = target.Name
			}
			guests[provider] = g
			creds[provider] = map[string]*ir.PlatformCredential{}
		}
		g.Deployables = append(g.Deployables, name)
		if d.platform.Credentials == nil {
			continue
		}
		for _, c := range d.platform.Credentials(r.platformContext(d)) {
			where := fmt.Sprintf("platform %s (provider %s, a guest of target %s) names", d.platform.Name, provider, r.target.Name)
			switch {
			case c.Secret == "":
				r.fail(CodeLowering, "%s a credential with no secret", where)
				continue
			case !envVarPattern.MatchString(c.Env):
				r.fail(CodeLowering, "%s secret %s read from environment variable %q, which is not a variable name", where, c.Secret, c.Env)
				continue
			case c.Config != "" && !parameterPattern.MatchString(c.Config):
				r.fail(CodeLowering, "%s secret %s bound to config key %q, which is not a valid config key", where, c.Secret, c.Config)
				continue
			}
			if prev := creds[provider][c.Secret]; prev != nil {
				if *prev != c {
					r.fail(CodeLowering, "%s secret %s twice, read two ways (%s and %s)", where, c.Secret, prev.Env, c.Env)
				}
				continue
			}
			if secret, ok := envs[c.Env]; ok && secret != c.Secret {
				r.fail(CodeLowering, "%s secret %s read from environment variable %s, which the run already sets from secret %s; a run sets one variable from one secret", where, c.Secret, c.Env, secret)
				continue
			}
			envs[c.Env] = c.Secret
			copied := c
			creds[provider][c.Secret] = &copied
		}
	}
	for _, provider := range slices.Sorted(maps.Keys(guests)) {
		g := guests[provider]
		for _, secret := range slices.Sorted(maps.Keys(creds[provider])) {
			g.Credentials = append(g.Credentials, creds[provider][secret])
		}
		out.Guests = append(out.Guests, g)
	}
}

// providerView is a copy of a resolved environment for a policy rule of
// provider's target (D63, issue #643): with guests, it holds the
// provider's deployables and the nodes they own, the edges between two of
// them and the secrets they read; the view of the target's own provider,
// "", also holds the nodes no deployable owns, such as its DNS records,
// and the environment's DNS and networks. A node the deployables of two
// providers own, such as an edge's key, is in both views. Without guests
// it is the whole environment. It is a copy, so a rule cannot change the
// result.
func providerView(out *ir.ResolvedEnvironment, provider string) (*ir.ResolvedEnvironment, error) {
	view, err := policyView(out)
	if err != nil || len(out.Guests) == 0 {
		return view, err
	}
	guestOf := map[string]string{}
	for _, g := range out.Guests {
		for _, name := range g.Deployables {
			guestOf[name] = g.Provider
		}
	}
	mine := func(name string) bool { return guestOf[name] == provider }
	view.Deployables = slices.DeleteFunc(view.Deployables, func(d *ir.ResolvedDeployable) bool { return !mine(d.Name) })
	view.Edges = slices.DeleteFunc(view.Edges, func(e *ir.Edge) bool { return !mine(e.From) || !mine(e.To) })
	view.Secrets = slices.DeleteFunc(view.Secrets, func(s *ir.StackSecret) bool {
		s.Readers = slices.DeleteFunc(s.Readers, func(reader string) bool { return !mine(reader) })
		return len(s.Readers) == 0
	})
	if view.Resources != nil {
		view.Resources.Resources = slices.DeleteFunc(view.Resources.Resources, func(res *ir.Resource) bool {
			owned := false
			for _, owner := range res.Owners {
				if out.Deployable(owner) == nil {
					continue
				}
				if mine(owner) {
					return false
				}
				owned = true
			}
			return owned || provider != ""
		})
	}
	if provider != "" {
		view.DNS = nil
		view.Networks = nil
	}
	return view, nil
}
