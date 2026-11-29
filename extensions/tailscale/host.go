package tailscale

import (
	"encoding/json"
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Managed BYO host compute platforms registered by the tailscale extension.
const (
	// HostServer deploys a server directly onto an onboarded Tailscale peer
	// (such as a Mac Mini or Linux box) over Tailscale SSH via launchd/systemd.
	HostServer = "tailscale.host"

	// HostWorker deploys a background worker directly onto an onboarded
	// Tailscale peer over Tailscale SSH via launchd/systemd.
	HostWorker = "tailscale.host-worker"

	defaultHostPort        = 8090
	defaultHostUser        = "superschematic"
	defaultMacOSInstallDir = "/usr/local/var/superschematic"
	defaultLinuxInstallDir = "/opt/superschematic"
)

// hostServerSettings is the JSON Schema of a server's settings on `tailscale.host`.
const hostServerSettings = `{
  "type": "object",
  "required": ["host", "os"],
  "properties": {
    "network": {"type": "string", "minLength": 1},
    "host": {"type": "string", "minLength": 1},
    "os": {"enum": ["macos", "linux"]},
    "arch": {"enum": ["arm64", "amd64"]},
    "port": {"type": "integer", "minimum": 1, "maximum": 65535},
    "serviceManager": {"enum": ["launchd", "systemd"]},
    "user": {"type": "string", "minLength": 1},
    "installDir": {"type": "string", "minLength": 1},
    "tailscaleServe": {"type": "boolean"}
  },
  "additionalProperties": false
}`

// hostWorkerSettings is the JSON Schema of a worker's settings on `tailscale.host-worker`.
const hostWorkerSettings = `{
  "type": "object",
  "required": ["host", "os"],
  "properties": {
    "network": {"type": "string", "minLength": 1},
    "host": {"type": "string", "minLength": 1},
    "os": {"enum": ["macos", "linux"]},
    "arch": {"enum": ["arm64", "amd64"]},
    "serviceManager": {"enum": ["launchd", "systemd"]},
    "user": {"type": "string", "minLength": 1},
    "installDir": {"type": "string", "minLength": 1}
  },
  "additionalProperties": false
}`

func hostNameOf(ctx registry.PlatformContext) any {
	base := slug(ctx.Environment.Stack + "-" + ctx.Environment.Name + "-" + ctx.Deployable.Name)
	if len(ctx.Environment.Parameters) == 0 {
		return base
	}
	parts := make(ir.Concat, 0, 1+len(ctx.Environment.Parameters)*2)
	parts = append(parts, base)
	for _, p := range ctx.Environment.Parameters {
		parts = append(parts, "-", ir.Parameter(p))
	}
	return parts
}

func hostAddressOf(ctx registry.PlatformContext) any {
	h, p := hostPrivateEndpoint(ctx)
	if h == "" || p <= 0 {
		return nil
	}
	return fmt.Sprintf("http://%s:%d", h, p)
}

func hostWorkerAddressOf(registry.PlatformContext) any { return nil }

func hostPrivateEndpoint(ctx registry.PlatformContext) (string, int) {
	hostName, _ := ctx.Deployable.Settings["host"].(string)
	if hostName == "" {
		return "", 0
	}
	return peerHostname(hostName), hostPortFromSettings(ctx.Deployable.Settings)
}

func hostPortFromSettings(settings map[string]any) int {
	if settings == nil {
		return defaultHostPort
	}
	switch v := settings["port"].(type) {
	case int:
		if v > 0 {
			return v
		}
	case float64:
		if int(v) > 0 {
			return int(v)
		}
	case json.Number:
		if n, err := v.Int64(); err == nil && n > 0 {
			return int(n)
		}
	}
	return defaultHostPort
}

func hostSettingString(settings map[string]any, key string) string {
	if settings == nil {
		return ""
	}
	s, _ := settings[key].(string)
	return strings.TrimSpace(s)
}

func hostSettingBool(settings map[string]any, key string) bool {
	if settings == nil {
		return false
	}
	b, _ := settings[key].(bool)
	return b
}

func (e Extension) lowerHostServer(ctx registry.PlatformContext) (registry.Lowered, error) {
	return e.lowerHost(ctx, true)
}

func (e Extension) lowerHostWorker(ctx registry.PlatformContext) (registry.Lowered, error) {
	return e.lowerHost(ctx, false)
}

func (e Extension) lowerHost(ctx registry.PlatformContext, isServer bool) (registry.Lowered, error) {
	d := ctx.Deployable
	env := ctx.Environment
	if d.Exposed {
		return registry.Lowered{}, registry.Unrealizable("%s %s on %s cannot be exposed publicly; managed BYO hosts are private to their Tailscale network (remove %s from @stack's expose)",
			d.Kind, d.Name, d.Platform, d.Name)
	}

	netName, err := resolveHostNetwork(d)
	if err != nil {
		return registry.Lowered{}, err
	}

	hostName := hostSettingString(d.Settings, "host")
	if hostName == "" {
		return registry.Lowered{}, registry.Unrealizable("%s %s on %s requires a host setting naming a peer of network %s", d.Kind, d.Name, d.Platform, netName)
	}

	hostOS := hostSettingString(d.Settings, "os")
	if hostOS != "macos" && hostOS != "linux" {
		return registry.Lowered{}, registry.Unrealizable("%s %s on %s requires os \"macos\" or \"linux\" (got %q)", d.Kind, d.Name, d.Platform, hostOS)
	}

	arch := hostSettingString(d.Settings, "arch")
	if arch == "" {
		if hostOS == "macos" {
			arch = "arm64"
		} else {
			arch = "amd64"
		}
	}

	svcMgr := hostSettingString(d.Settings, "serviceManager")
	if svcMgr == "" {
		if hostOS == "macos" {
			svcMgr = "launchd"
		} else {
			svcMgr = "systemd"
		}
	}
	if hostOS == "macos" && svcMgr != "launchd" {
		return registry.Lowered{}, registry.Unrealizable("%s %s targets macos, which requires serviceManager \"launchd\" (got %q)", d.Kind, d.Name, svcMgr)
	}
	if hostOS == "linux" && svcMgr != "systemd" {
		return registry.Lowered{}, registry.Unrealizable("%s %s targets linux, which requires serviceManager \"systemd\" (got %q)", d.Kind, d.Name, svcMgr)
	}

	user := hostSettingString(d.Settings, "user")
	if user == "" {
		user = defaultHostUser
	}
	installDir := hostSettingString(d.Settings, "installDir")
	if installDir == "" {
		if hostOS == "macos" {
			installDir = defaultMacOSInstallDir
		} else {
			installDir = defaultLinuxInstallDir
		}
	}
	if !strings.HasPrefix(installDir, "/") {
		return registry.Lowered{}, registry.Unrealizable("%s %s installDir %q must be an absolute path", d.Kind, d.Name, installDir)
	}

	var unitName string
	switch svcMgr {
	case "launchd":
		unitName = fmt.Sprintf("com.superschematic.%s.%s.%s", slug(env.Stack), slug(env.Name), slug(d.Name))
	case "systemd":
		unitName = fmt.Sprintf("superschematic-%s-%s-%s.service", slug(env.Stack), slug(env.Name), slug(d.Name))
	}

	port := 0
	tailscaleServe := false
	if isServer {
		port = hostPortFromSettings(d.Settings)
		tailscaleServe = hostSettingBool(d.Settings, "tailscaleServe")
	}

	return registry.Lowered{
		Host: &ir.ResolvedHost{
			Network:        netName,
			Host:           hostName,
			Hostname:       peerHostname(hostName),
			OS:             hostOS,
			Arch:           arch,
			Port:           port,
			ServiceManager: svcMgr,
			User:           user,
			InstallDir:     strings.TrimRight(installDir, "/"),
			UnitName:       unitName,
			TailscaleServe: tailscaleServe,
		},
	}, nil
}

func resolveHostNetwork(d ir.ResolvedDeployable) (string, error) {
	want := hostSettingString(d.Settings, "network")
	var matched []string
	for _, att := range d.Networks {
		if att.Provider != Platform || att.Mode != ir.NetworkModeHost {
			continue
		}
		if want != "" {
			if att.Network == want {
				return att.Network, nil
			}
			continue
		}
		matched = append(matched, att.Network)
	}
	if want != "" {
		return "", registry.Unrealizable("%s %s on %s names network %s, which is not an enabled tailscale @network attached to %s; add %s to %s's members",
			d.Kind, d.Name, d.Platform, want, d.Name, d.Name, want)
	}
	switch len(matched) {
	case 0:
		return "", registry.Unrealizable("%s %s on %s must belong to an enabled tailscale @network; add %s to a @network's members",
			d.Kind, d.Name, d.Platform, d.Name)
	case 1:
		return matched[0], nil
	default:
		return "", registry.Unrealizable("%s %s on %s belongs to multiple tailscale networks (%s); set network in %s's settings",
			d.Kind, d.Name, d.Platform, strings.Join(matched, ", "), d.Name)
	}
}
