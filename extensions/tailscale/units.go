package tailscale

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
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
	fmt.Fprintf(&b, "Description=SuperSchematic %s (%s)\n", deployableName, host.UnitName)
	b.WriteString("After=network-online.target tailscaled.service\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if host.User != "" && host.User == "root" {
		fmt.Fprintf(&b, "User=%s\n", host.User)
	}
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", host.InstallDir)
	fmt.Fprintf(&b, "ExecStart=%s\n", execPath)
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

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}
