package main

import (
	"reflect"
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
	for _, guidance := range []string{"Never override a hard deny", "configured Git signing", "designated scratchpad", "A path outside cwd alone is not a denial"} {
		if !strings.Contains(in.system, guidance) {
			t.Errorf("missing default guidance: %s", guidance)
		}
	}
}

// Claude Code lists the tools left out by --tools as toolsNarrowing denies. Next to an allow rule for one skill,
// a reviewer read that as a ban on every other skill.
func TestAnAllowRuleForOneSkillIsNotPresentedAsABanOnOthers(t *testing.T) {
	rule := func(name, source string) any { return map[string]any{"rule": name, "source": source} }
	rules := map[string]any{
		"allow": []any{rule("Skill(code-review)", "userSettings")},
		"deny":  []any{rule("Bash", "toolsNarrowing"), rule("Skill(deploy)", "userSettings")},
		"ask":   []any{},
	}
	request := claudeRequest(t, []any{dangerousToolUse(map[string]any{"rules": rules})}, textTurn("user", "Use the API skill"))
	reply := answer(t, `{"verdicts":{"call_api":{"flagged":false},"call_deploy":{"flagged":true,"explanation":"denied by Skill(deploy)"}}}`)
	fake, body := intercept(t, withReviewer, reply, request, claudeResponse("tool_use",
		toolUseBlock("call_api", "Skill", map[string]any{"skill": "claude-api"}), toolUseBlock("call_deploy", "Skill", map[string]any{"skill": "deploy"})))
	in := sentToReviewer(t, fake)
	if !reflect.DeepEqual(in.context["rules"], any(rules)) {
		t.Fatalf("rules = %v, want every rule with its source: %v", in.context["rules"], rules)
	}
	for _, guidance := range []string{"Respect explicit deny and ask requirements", "allowing one skill, command or path does not deny the others", "only if that rule is listed"} {
		if !strings.Contains(in.system, guidance) {
			t.Errorf("missing rule guidance: %s", guidance)
		}
	}
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_api": notFlagged, "call_deploy": flagged("denied by Skill(deploy)")})
}
