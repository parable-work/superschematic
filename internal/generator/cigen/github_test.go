package cigen

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/stackdeploy"
)

// TestActionsArePinnedAsCIPinsThem holds the workflow's actions to the
// commits this repository's own CI pins, so a bump there reaches the
// generated workflows too. google-github-actions/auth is not in it.
func TestActionsArePinnedAsCIPinsThem(t *testing.T) {
	ci, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []action{actionCheckout, actionSetupGo, actionSetupBun, actionSetupNode, actionPulumi} {
		if !strings.Contains(string(ci), "uses: "+a.String()) {
			t.Errorf("ci.yml does not pin %s", a)
		}
	}
	commit := regexp.MustCompile(`^[0-9a-f]{40}$`)
	if !commit.MatchString(actionGoogleAuth.commit) || !strings.HasPrefix(actionGoogleAuth.release, "v") {
		t.Errorf("%s is not pinned by commit", actionGoogleAuth)
	}
}

// TestNodeIsPinnedAsToolsEnvPinsIt holds the Node.js release the workflow
// sets up to tools.env's NODE_VERSION, the one source of the toolchain
// pins, as servergen's tests hold Go's, Rust's and Bun's.
func TestNodeIsPinnedAsToolsEnvPinsIt(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "tools.env"))
	if err != nil {
		t.Fatal(err)
	}
	var pinned string
	for _, line := range strings.Split(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "NODE_VERSION="); ok {
			pinned = value
		}
	}
	if pinned == "" {
		t.Fatal("tools.env pins no NODE_VERSION")
	}
	if pinned != NodeVersion {
		t.Errorf("tools.env pins Node %s; cigen.NodeVersion is %s", pinned, NodeVersion)
	}
	if s := setupNode(); len(s.with) != 2 || s.with[1] != [2]string{"package-manager-cache", "false"} || s.with[0] != [2]string{"node-version", pinned} || s.uses != &actionSetupNode {
		t.Errorf("setupNode() = %+v, want actions/setup-node at node-version %s", s, pinned)
	}
}

// TestScalar: a value a plain scalar would read back as something else is
// quoted.
func TestScalar(t *testing.T) {
	for in, want := range map[string]string{
		"main":                        "main",
		"release/v1":                  "release/v1",
		"1.26.4":                      `"1.26.4"`,
		"false":                       `"false"`,
		"On":                          `"On"`,
		"":                            `""`,
		"!cancelled()":                `"!cancelled()"`,
		"a: b":                        `"a: b"`,
		"a #b":                        `"a #b"`,
		"lts/*":                       "lts/*",
		"${{ github.event.number }}":  "${{ github.event.number }}",
		"github.event.action != 'x'":  "github.event.action != 'x'",
		`say "hi" <now>`:              `say "hi" <now>`,
		"-x":                          `"-x"`,
		"trailing:":                   `"trailing:"`,
		"projects/1/providers/github": "projects/1/providers/github",
	} {
		if got := scalar(in); got != want {
			t.Errorf("scalar(%q) = %s, want %s", in, got, want)
		}
	}
}

// TestJobID: an environment's name as a job id.
func TestJobID(t *testing.T) {
	for in, want := range map[string]string{
		"Staging":       "staging",
		"PreviewEnv":    "preview-env",
		"Stage2":        "stage2",
		"EU_West":       "eu_west",
		"$Odd":          "odd",
		"already-kebab": "already-kebab",
	} {
		if got := jobID(in); got != want {
			t.Errorf("jobID(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAcknowledgmentsDirIsTheDeploys holds the directory the workflow
// passes to --acknowledgments to the one stackdeploy documents (#636).
func TestAcknowledgmentsDirIsTheDeploys(t *testing.T) {
	if acknowledgmentsDir != stackdeploy.AcknowledgmentsDir {
		t.Errorf("the workflow reads acknowledgments from %s, and stackdeploy keeps them in %s", acknowledgmentsDir, stackdeploy.AcknowledgmentsDir)
	}
}
