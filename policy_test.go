package main

import (
	"strings"
	"testing"
)

func TestCompactPolicyReachesReviewerWithSessionRules(t *testing.T) {
	mode := map[string]any{
		"environment": []string{"$defaults", "Scratchpad: /tmp/session-123/scratchpad"},
		"allow":       []string{"Signed commits allowed"},
		"soft_deny":   []string{"Ask before publishing"},
		"hard_deny":   []string{"Never print keys"},
	}
	request := claudeRequest(t, []any{dangerousToolUse(map[string]any{"auto_mode": mode})}, textTurn("user", "Check the status"))
	fake, _ := intercept(t, withReviewer, answer(t, `{"verdicts":{"call_ls":{"flagged":false}}}`), request, claudeResponse("tool_use", lsCall))
	in := sentToReviewer(t, fake)
	for _, rule := range []string{"$defaults", "Scratchpad: /tmp/session-123/scratchpad", "Signed commits allowed", "Ask before publishing", "Never print keys"} {
		if !strings.Contains(in.prompt, rule) || (rule != "$defaults" && strings.Contains(in.system, rule)) {
			t.Errorf("expected %q in session context only", rule)
		}
	}
	for _, guidance := range []string{"Never override a hard deny", "configured Git signing", "designated scratchpad", "A path outside cwd alone is not a denial", "allowing one skill, command or path does not deny the others"} {
		if !strings.Contains(in.system, guidance) {
			t.Errorf("missing default guidance: %s", guidance)
		}
	}
}
