package tailscale

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

// RenderEnvFile formats runtime environment variables as a POSIX sh export file
// intended to be stored at mode 0600 and sourced by the service wrapper script.
// Single-quoting preserves multi-line PEM keys, JSON values, `$`, and `%`
// losslessly without shell expansion.
func RenderEnvFile(env map[string]string) string {
	var b strings.Builder
	b.WriteString("# Managed by SuperSchematic. Mode 0600; do not commit.\n")
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellSingleQuote(env[k]))
	}
	return b.String()
}

// RenderWrapperScript renders a POSIX sh exec wrapper (mode 0700) that loads
// the mode-0600 env file and execs the release binary so secrets never appear
// in launchd plists, systemd unit files, or process argv.
func RenderWrapperScript(envPath, binPath string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -eu\n")
	b.WriteString("set -a\n")
	fmt.Fprintf(&b, ". %s\n", shellSingleQuote(envPath))
	b.WriteString("set +a\n")
	fmt.Fprintf(&b, "exec %s \"$@\"\n", shellSingleQuote(binPath))
	return b.String()
}

// RenderWorkerdWrapperScript renders a POSIX sh exec wrapper (mode 0700) that
// sources the mode-0600 env file, prepares the host's data directory,
// optionally resolves the peer's private Tailscale IPv4 (`tailscale ip -4`)
// for multi-host `workerd` clustering over Tailscale mesh, and execs
// `workerd serve` with the config the bundle holds: a workerd.capnp, or the
// wrangler.jsonc of an archive the caller made, or of a release an earlier
// version deployed, which a rollback starts under this script.
func RenderWorkerdWrapperScript(envPath, bundleLink string, host ir.ResolvedHost) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("set -eu\n")
	b.WriteString("set -a\n")
	fmt.Fprintf(&b, ". %s\n", shellSingleQuote(envPath))
	b.WriteString("set +a\n")

	workerdBin := "workerd"
	experimental := false
	clusterBucket := ""
	clusterPort := defaultWorkerdClusterPort
	if host.Workerd != nil {
		if host.Workerd.WorkerdBin != "" {
			workerdBin = host.Workerd.WorkerdBin
		}
		experimental = host.Workerd.Experimental
		clusterBucket = host.Workerd.ClusterBucket
		if host.Workerd.ClusterPort > 0 {
			clusterPort = host.Workerd.ClusterPort
		}
	}

	dataDir := hostWorkerdDataDir(host)
	fmt.Fprintf(&b, "mkdir -p %s\n", shellSingleQuote(hostWorkerdObjectsDir(dataDir)))
	bindHost := "0.0.0.0"
	if host.TailscaleServe {
		bindHost = "127.0.0.1"
	}
	port := host.Port
	if port <= 0 {
		port = defaultHostPort
	}

	serve := "exec " + shellSingleQuote(workerdBin) + " serve"
	if experimental || clusterBucket != "" {
		serve += " --experimental"
	}
	serve += " --socket-addr " + shellSingleQuote(fmt.Sprintf("http=%s:%d", bindHost, port))
	if clusterBucket != "" {
		fmt.Fprintf(&b, "export WORKERD_CLUSTER_BUCKET=%s\n", shellSingleQuote(clusterBucket))
		b.WriteString("TS_IP=\"$(tailscale ip -4 | head -n1)\"\n")
		b.WriteString("if [ -z \"$TS_IP\" ]; then echo 'failed to resolve Tailscale IPv4 address' >&2; exit 1; fi\n")
		serve += fmt.Sprintf(` --cluster-addr "${TS_IP}:%d" --cluster-advertise "${TS_IP}:%d"`, clusterPort, clusterPort)
	}
	bundle := strings.TrimRight(bundleLink, "/")
	config := shellSingleQuote(bundle + "/" + hostWorkerdConfigFile)
	fmt.Fprintf(&b, "if [ -f %s ]; then\n  %s %s \"$@\"\nfi\n", config, serve, config)
	// workerd takes --data-dir for a wrangler config alone; a workerd.capnp
	// names its own directories.
	fmt.Fprintf(&b, "%s --data-dir %s %s \"$@\"\n", serve, shellSingleQuote(dataDir), shellSingleQuote(bundle+"/"+workerdconfig.DefaultFilename))
	return b.String()
}

// RenderLaunchdPlist renders a macOS launchd property list for a managed BYO
// host service. It invokes execPath (the wrapper script) so secrets remain
// confined to the 0600 env file.
func RenderLaunchdPlist(host ir.ResolvedHost, execPath, stdoutLog, stderrLog string) string {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n")
	b.WriteString("<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", xmlEscape(host.UnitName))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(execPath))
	b.WriteString("  </array>\n")
	fmt.Fprintf(&b, "  <key>WorkingDirectory</key>\n  <string>%s</string>\n", xmlEscape(host.InstallDir))
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", xmlEscape(stdoutLog))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", xmlEscape(stderrLog))
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.String()
}

// RenderSystemdUnit renders a Linux systemd unit file for a managed BYO host
// service. It invokes execPath (the wrapper script) so secrets remain confined
// to the 0600 env file.
func RenderSystemdUnit(host ir.ResolvedHost, deployableName, execPath string) string {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=SuperSchematic %s (%s)\n", systemdText(deployableName), systemdText(host.UnitName))
	b.WriteString("After=network-online.target tailscaled.service\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if host.User != "" && host.User == "root" {
		fmt.Fprintf(&b, "User=%s\n", systemdText(host.User))
	}
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", systemdText(host.InstallDir))
	fmt.Fprintf(&b, "ExecStart=%s\n", systemdExecArg(execPath))
	b.WriteString("Restart=always\n")
	b.WriteString("RestartSec=3\n")
	b.WriteString("NoNewPrivileges=true\n\n")
	b.WriteString("[Install]\n")
	if host.User == "root" {
		b.WriteString("WantedBy=multi-user.target\n")
	} else {
		b.WriteString("WantedBy=default.target\n")
	}
	return b.String()
}

// systemdText is s as the value of a systemd unit setting that expands
// specifiers, as Description, User and WorkingDirectory do: each % is
// doubled, so systemd reads it as itself. A line break has no escape in
// such a value: lowering refuses an installDir or a user with one, and
// every other value is a name.
func systemdText(s string) string {
	return strings.ReplaceAll(s, "%", "%%")
}

// systemdExecArgPattern is an ExecStart word systemd reads as itself.
var systemdExecArgPattern = regexp.MustCompile(`^[A-Za-z0-9._/@+:,=~-]+$`)

// systemdExecArg is s as one word of an ExecStart command line: as it is
// when systemd reads it as itself, else double-quoted, with a backslash, a
// double quote and a control character C-escaped, and each $ and %
// doubled, so systemd neither splits it at a space nor expands a variable
// or a specifier in it.
func systemdExecArg(s string) string {
	if systemdExecArgPattern.MatchString(s) {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '"':
			b.WriteString(`\"`)
		case r == '$':
			b.WriteString("$$")
		case r == '%':
			b.WriteString("%%")
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}
