package tailscale

import (
	"context"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

type bootstrapper struct {
	ext Extension
}

func (e Extension) bootstrapper() registry.NetworkBootstrapper {
	return bootstrapper{ext: e}
}

func (b bootstrapper) BootstrapNetwork(ctx context.Context, req registry.NetworkBootstrapRequest) (*registry.BootstrapResult, error) {
	if req.Environment == nil || req.Network == nil {
		return nil, fmt.Errorf("tailscale bootstrap: missing environment or network")
	}
	if req.Secrets == nil {
		return nil, fmt.Errorf("tailscale bootstrap: target %s has no secret store to store tailnet credentials", req.Environment.Target)
	}
	logf := func(format string, args ...any) {
		if req.Log != nil {
			_, _ = fmt.Fprintf(req.Log, format+"\n", args...)
		}
	}

	// If tailnetId is already set in the environment's network values,
	// bootstrap is idempotent: keep the tailnet and let stackdeploy prompt for
	// any missing OAuth credentials (supporting pre-created dedicated tailnets).
	if existing, _ := req.Network.Values["tailnetId"].(string); strings.TrimSpace(existing) != "" {
		logf("tailscale network %s already uses tailnet %s", req.Network.Name, existing)
		return &registry.BootstrapResult{
			Values: []registry.BootstrapValue{{
				Network:  req.Network.Name,
				Provider: Platform,
				Key:      "tailnetId",
				Value:    existing,
				Beside:   "provider",
			}},
		}, nil
	}

	orgID := strings.TrimSpace(b.ext.getenv(EnvOrgClientID))
	orgSecret := strings.TrimSpace(b.ext.getenv(EnvOrgClientSecret))
	if orgID == "" || orgSecret == "" {
		return nil, fmt.Errorf(
			"network %s has no tailnetId; set %s and %s (a Tailscale org OAuth client with tailnets:write) to create a dedicated tailnet automatically, "+
				"or create a dedicated tailnet manually and set tailscale: { tailnetId: \"<id>\" } on %s in your stack schema",
			req.Network.Name, EnvOrgClientID, EnvOrgClientSecret, req.Environment.Environment,
		)
	}

	displayName, _ := req.Network.Values["displayName"].(string)
	if strings.TrimSpace(displayName) == "" {
		displayName = slug(req.Environment.Stack + "-" + req.Environment.Environment + "-" + req.Network.Name)
	}

	logf("creating isolated Tailscale tailnet %q for network %s", displayName, req.Network.Name)
	created, err := b.ext.client().CreateTailnet(ctx, OAuthCredentials{
		ClientID:     orgID,
		ClientSecret: orgSecret,
	}, displayName)
	if err != nil {
		return nil, fmt.Errorf("create Tailscale tailnet %q: %w", displayName, err)
	}

	idCred, secretCred := credentialIDs(req.Environment.Stack, req.Environment.Environment, req.Network.Name)
	if err := req.Secrets.Set(ctx, req.Environment, idCred.Secret, []byte(created.OAuthClientID)); err != nil {
		return nil, fmt.Errorf("store tailnet OAuth client ID in %s: %w", idCred.Secret, err)
	}
	if err := req.Secrets.Set(ctx, req.Environment, secretCred.Secret, []byte(created.OAuthClientSecret)); err != nil {
		return nil, fmt.Errorf("store tailnet OAuth client secret in %s: %w", secretCred.Secret, err)
	}
	logf("created tailnet %s and stored single-tailnet OAuth credentials in %s and %s", created.ID, idCred.Secret, secretCred.Secret)

	return &registry.BootstrapResult{
		Values: []registry.BootstrapValue{{
			Network:  req.Network.Name,
			Provider: Platform,
			Key:      "tailnetId",
			Value:    created.ID,
			Beside:   "provider",
		}},
	}, nil
}
