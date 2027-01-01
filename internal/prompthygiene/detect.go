// Package prompthygiene detects common prompt patterns in schema text and
// exported agent instructions. Callers decide how to report matches.
package prompthygiene

import (
	"regexp"
	"slices"
	"strings"
)

var (
	// Match ALL-CAPS urgency markers with punctuation and emphatic phrases.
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

// Match generic reasoning and verification instructions while leaving
// domain guidance such as "verify the signature" alone.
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
