package prompthygiene

import (
	"slices"
	"testing"
)

func TestBoosters(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"", nil},
		{"Callers MUST supply an RFC 4122 UUID.", nil},
		{"Always verify the refund reason in plain text.", nil},
		{"NEVER skip. ALWAYS retry. NEVER skip.", []string{"ALWAYS", "NEVER"}},
		{"YOU MUST act. IMPORTANT: retry. YOU MUST act.", []string{"IMPORTANT:", "YOU MUST"}},
		{"MUST retry. ALWAYS check. CRITICAL!", []string{"CRITICAL!"}},
	} {
		if got := DetectPromptBoosters(tc.text); !slices.Equal(got, tc.want) {
			t.Errorf("DetectPromptBoosters(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestLegacyScaffolds(t *testing.T) {
	if got := DetectLegacyScaffolds("Verify the webhook signature before accepting the payload."); len(got) != 0 {
		t.Errorf("unexpected warning for domain guidance %v", got)
	}
	text := "Show your work and think step-by-step. SHOW YOUR WORK."
	if got := DetectLegacyScaffolds(text); !slices.Equal(got, []string{"think step by step", "show your work"}) {
		t.Errorf("DetectLegacyScaffolds(%q) = %v", text, got)
	}
}
