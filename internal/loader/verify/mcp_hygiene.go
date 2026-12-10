package verify

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	ir "github.com/parable-work/superschematic/ir"
)

const (
	// MCPVisibleToolSprawlThreshold is the number of visible @mcp tools in a
	// single API above which checkMCPHygiene emits a tool-sprawl warning.
	// Wide flat tool surfaces bloat model context and hurt tool selection;
	// operators can hide internal operations, scope agent definitions via
	// definition.tools, or expose progressive discovery through VFS (/ops/).
	MCPVisibleToolSprawlThreshold = 25

	// MCPInstructionsMaxChars is the maximum recommended length (in Unicode
	// characters) for outputs.api.mcpInstructions before checkMCPHygiene warns
	// to move long reference tables into on-demand VFS man-pages or resources.
	MCPInstructionsMaxChars = 4000
)

var (
	// boosterEmphaticRe matches explicit prompt-shouting cues: ALL-CAPS
	// urgency markers followed by ':' or '!', or multi-word imperative
	// shouts like "YOU MUST" / "DO NOT EVER".
	boosterEmphaticRe = regexp.MustCompile(`\b(?:IMPORTANT|CRITICAL|MANDATORY|ALWAYS|NEVER|MUST)\s*[:!]|\b(?:YOU MUST|DO NOT EVER)\b`)

	// boosterTokenRe matches standalone ALL-CAPS urgency words. Requiring at
	// least two occurrences avoids false positives on incidental RFC-2119
	// terms while catching repetitive prompt shouting ("ALWAYS ... NEVER ...").
	boosterTokenRe = regexp.MustCompile(`\b(?:IMPORTANT|CRITICAL|MANDATORY|MUST|ALWAYS|NEVER)\b`)
)

type scaffoldPattern struct {
	label string
	re    *regexp.Regexp
}

// legacyScaffoldPatterns matches legacy chain-of-thought and verification
// ritual instructions that hobble frontier reasoning models. Patterns are
// intentionally specific so plain domain guidance ("verify the signature")
// never triggers false positives.
var legacyScaffoldPatterns = []scaffoldPattern{
	{label: "think step by step", re: regexp.MustCompile(`(?i)\bthink\s+step[\s-]+by[\s-]+step\b`)},
	{label: "step-by-step reasoning", re: regexp.MustCompile(`(?i)\bstep[\s-]+by[\s-]+step\s+(?:reasoning|thinking)\b`)},
	{label: "show your work", re: regexp.MustCompile(`(?i)\bshow\s+your\s+work\b`)},
	{label: "use a scratchpad", re: regexp.MustCompile(`(?i)\buse\s+a\s+scratchpad\b`)},
	{label: "write your thoughts in <thinking>", re: regexp.MustCompile(`(?i)\bwrite\s+your\s+thoughts\s+in\s+<thinking>`)},
	{label: "before answering, think", re: regexp.MustCompile(`(?i)\bbefore\s+answering,?\s+think\b`)},
	{label: "always double-check", re: regexp.MustCompile(`(?i)\balways\s+double[\s-]+check\b`)},
	{label: "always verify your work", re: regexp.MustCompile(`(?i)\balways\s+verify\s+your\s+work\b`)},
	{label: "double-check every", re: regexp.MustCompile(`(?i)\bdouble[\s-]+check\s+every\b`)},
	{label: "verify twice", re: regexp.MustCompile(`(?i)\bverify\s+twice\b`)},
	{label: "re-read every", re: regexp.MustCompile(`(?i)\bre[\s-]?read\s+every\b`)},
}

// DetectPromptBoosters returns deduplicated, sorted ALL-CAPS urgency cues when
// text exhibits prompt-shouting emphasis (e.g. "IMPORTANT:", "CRITICAL!",
// "YOU MUST", or 2+ ALL-CAPS booster tokens in one block).
func DetectPromptBoosters(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range boosterEmphaticRe.FindAllString(text, -1) {
		cue := strings.TrimSpace(m)
		if !seen[cue] {
			seen[cue] = true
			out = append(out, cue)
		}
	}
	if len(out) == 0 {
		tokens := boosterTokenRe.FindAllString(text, -1)
		if len(tokens) >= 2 {
			for _, tok := range tokens {
				if !seen[tok] {
					seen[tok] = true
					out = append(out, tok)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// DetectLegacyScaffolds returns the canonical labels of any legacy reasoning
// or verification-ritual phrases found in text, in deterministic order.
func DetectLegacyScaffolds(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []string
	for _, p := range legacyScaffoldPatterns {
		if p.re.MatchString(text) {
			out = append(out, p.label)
		}
	}
	return out
}

// checkMCPHygiene emits non-blocking warnings for MCP tool-surface and prompt
// anti-patterns that degrade autonomous agent harnesses:
//   - confirming invocation policy (e.g. "ask") on a read_only tool
//   - wide flat tool surfaces (> MCPVisibleToolSprawlThreshold visible tools)
//   - ALL-CAPS prompt booster spam in @docs or outputs.api.mcpInstructions
//   - legacy reasoning/verification scaffolds in @docs or mcpInstructions
//   - oversized standing outputs.api.mcpInstructions (> MCPInstructionsMaxChars)
func checkMCPHygiene(schema *ir.Schema, in Input, r *Result) {
	if schema.Kind != ir.SchemaKindAPI {
		return
	}
	policy := in.registry().ToolInvocationPolicy()
	visibleTools := 0

	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.MCP == nil || op.MCP.Hidden {
				continue
			}
			visibleTools++
			owner := set.Name + "." + op.Name
			handle := op.MCP.Handle
			if handle == "" {
				handle = op.Name
			}

			if op.Docs != nil && op.Docs.ReplayMode == ir.DocsReplayModeReadOnly {
				invVal := op.MCP.Invocation.Value
				if invVal != "" && policy.Confirms(invVal) {
					r.warnf("", "%s: visible @mcp tool %s declares replayMode read_only with %s %q; requiring human confirmation on a read-only tool slows autonomous agent loops without protecting state—prefer %q unless the read itself is sensitive", owner, handle, policy.Key, invVal, policy.Default)
				}
			}

			if op.Docs != nil {
				checkPromptText(owner+" (@docs.description)", op.Docs.Description, r)
				checkPromptText(owner+" (@docs.useWhen)", op.Docs.UseWhen, r)
				checkPromptText(owner+" (@docs.doNotUseWhen)", op.Docs.DoNotUseWhen, r)
				checkPromptText(owner+" (@docs.success)", op.Docs.Success, r)
			}
		}
	}

	if visibleTools > MCPVisibleToolSprawlThreshold {
		r.warnf("", "%s: exposes %d visible @mcp tools (> %d); large flat tool surfaces bloat model context and hurt selection—hide internal operations with @mcp({ hidden: true, reason }), scope agent definitions via definition.tools, or expose progressive discovery via the VFS (/ops/)", schema.Name, visibleTools, MCPVisibleToolSprawlThreshold)
	}

	if trimmed := strings.TrimSpace(in.MCPInstructions); trimmed != "" {
		subject := schema.Name + " (outputs.api.mcpInstructions)"
		if n := utf8.RuneCountInString(trimmed); n > MCPInstructionsMaxChars {
			r.warnf("", "%s: standing MCP instructions are %d characters (> %d); move long reference material into VFS /ops/ man-pages or on-demand resources so every session starts lean", subject, n, MCPInstructionsMaxChars)
		}
		checkPromptText(subject, trimmed, r)
	}
}

func checkPromptText(subject, text string, r *Result) {
	if boosters := DetectPromptBoosters(text); len(boosters) > 0 {
		r.warnf("", "%s: prompt booster emphasis (%s) can cause over-triggering in modern models; state the concrete constraint and its reason in plain language instead", subject, strings.Join(boosters, ", "))
	}
	if scaffolds := DetectLegacyScaffolds(text); len(scaffolds) > 0 {
		r.warnf("", "%s: legacy reasoning or verification scaffold (%s) can hobble modern models; prefer concise domain invariants and let agent effort/pacing control reasoning depth", subject, strings.Join(scaffolds, ", "))
	}
}
