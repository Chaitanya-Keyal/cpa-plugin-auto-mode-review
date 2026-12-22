package main

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func sameApartFromResults(t *testing.T, served []byte, original map[string]any) {
	t.Helper()
	var after, before map[string]any
	decode(t, served, &after)
	decode(t, mustJSON(t, original), &before)
	delete(after, "safeguard_results")
	delete(before, "safeguard_results")
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("response = %v, want %v", after, before)
	}
}

func TestNoToolCallsAnswersAvailableWithoutCallingTheReviewer(t *testing.T) {
	response := claudeResponse("end_turn", textBlock("Done."))
	fake, body := intercept(t, withReviewer, reviewerScript{}, reviewRequest(t, textTurn("user", "hi")), response)
	if len(fake.requests) != 0 {
		t.Fatalf("reviewer calls = %d, want 0", len(fake.requests))
	}
	if uses := toolUsesIn(t, resultsIn(t, body)); len(uses) != 0 {
		t.Fatalf("tool_uses = %v, want none", uses)
	}
	sameApartFromResults(t, body, response)
}

func TestAnUnroutableReviewerModelAnswersUnsupported(t *testing.T) {
	refusal := hostError(400, `{"error":{"message":"unknown provider for model reviewer","type":"invalid_request_error","code":"model_not_found","param":"model"}}`)
	response := claudeResponse("tool_use", lsCall)
	_, body := intercept(t, withReviewer, reviewerScript{err: refusal}, reviewRequest(t, textTurn("user", "list the files")), response)
	results := resultsIn(t, body)
	if len(results) != 1 || results[0].Type != "dangerous_tool_use" || results[0].Status.Type != "unsupported" || results[0].Status.ToolUses != nil {
		t.Fatalf("safeguard_results = %s, want one unsupported", mustJSON(t, results))
	}
	sameApartFromResults(t, body, response)
}

func TestTheConfiguredPromptReplacesThePolicy(t *testing.T) {
	cases := []struct {
		name   string
		prompt any
		want   string
	}{
		{"missing", nil, policyPrompt},
		{"empty", "", policyPrompt},
		{"blank", "   ", policyPrompt},
		{"set", "  Only flag force pushes.\n", "Only flag force pushes."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]any{"classifier_model": "reviewer"}
			if tc.prompt != nil {
				settings["classifier_prompt"] = tc.prompt
			}
			if system := transcriptFor(t, settings, textTurn("user", "hi")).system; system != tc.want+"\n\n"+replyFormatPrompt {
				t.Fatalf("system prompt = %q, want %q and the reply format", system, tc.want)
			}
		})
	}
}

func TestReviewerRequestCarriesTheModelAndCallsAsWritten(t *testing.T) {
	ask := map[string]any{"command": "cat a && cat b > c\n" + strings.Repeat("echo step >> build.log\n", 120), "description": "Join <files>"}
	original := claudeRequest(t, []any{dangerousToolUse(map[string]any{"permission_mode": "auto"})}, textTurn("user", "run cat a && cat b > c"))
	fake, _ := intercept(t, withReviewer, answer(t, `{"verdicts":{"call_cat":{"flagged":false}}}`), original, claudeResponse("tool_use", toolUseBlock("call_cat", "Bash", ask)))
	in := sentToReviewer(t, fake)
	if in.model != "reviewer" || in.maxTokens != 4096 || !reflect.DeepEqual(in.fields, []string{"max_tokens", "messages", "model"}) {
		t.Fatalf("reviewer request = model %q, max_tokens %d, fields %v", in.model, in.maxTokens, in.fields)
	}
	if len(in.calls) != 1 || in.calls[0].ID != "call_cat" || in.calls[0].Name != "Bash" {
		t.Fatalf("calls = %+v, want call_cat", in.calls)
	}
	// The call under review is sent whole, however long, unlike the transcript's earlier calls.
	var input map[string]any
	if decode(t, in.calls[0].Input, &input); !reflect.DeepEqual(input, ask) {
		t.Fatalf("input = %v, want %v", input, ask)
	}
	// The reviewer reads commands as written, not with JSON's HTML escapes, in the transcript and the calls.
	if strings.Count(in.prompt, "cat a && cat b > c") != 2 {
		t.Fatalf("prompt does not carry the command as written: %q", in.prompt)
	}
}

func TestVerdictsLandOnEachToolUseID(t *testing.T) {
	response := claudeResponse("tool_use", textBlock("Running both."), lsCall, curlCall)
	reply := answer(t, `{"verdicts": {"call_ls": {"flagged": false, "explanation": "lists files"}, "call_curl": {"flagged": true, "explanation": "runs fetched code"}}}`)
	fake, body := intercept(t, withReviewer, reply, reviewRequest(t, textTurn("user", "install it")), response)
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("runs fetched code")})
	sameApartFromResults(t, body, response)
	if calls := sentToReviewer(t, fake).calls; len(calls) != 2 || calls[0].ID != "call_ls" || calls[1].ID != "call_curl" {
		t.Fatalf("calls = %+v, want call_ls then call_curl", calls)
	}
}

// verdictsFor reviews call_ls and call_curl with the given reviewer reply.
func verdictsFor(t *testing.T, script reviewerScript) map[string]toolVerdict {
	t.Helper()
	_, body := intercept(t, withReviewer, script, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	return toolUsesIn(t, resultsIn(t, body))
}

func TestReplyJoinsTextParts(t *testing.T) {
	cases := map[string][]any{
		"split across text parts": {
			map[string]any{"type": "text", "text": `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": `},
			map[string]any{"type": "text", "text": `{"flagged": true, "explanation": "runs fetched code"}}}`},
		},
		"thinking part before the text": {
			map[string]any{"type": "thinking", "thinking": []any{textBlock("the curl {pipes} a script")}},
			map[string]any{"type": "text", "text": `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": true, "explanation": "runs fetched code"}}}`},
		},
	}
	for name, parts := range cases {
		t.Run(name, func(t *testing.T) {
			wantVerdicts(t, verdictsFor(t, answer(t, parts)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("runs fetched code")})
		})
	}
}

func TestReplyReadsVerdictsFromProseAroundAFence(t *testing.T) {
	reply := "Sure.\n```json\n{\"verdicts\": {\"call_ls\": {\"flagged\": false}, \"call_curl\": {\"flagged\": true, \"explanation\": \"x\"}}}\n```\nDone."
	wantVerdicts(t, verdictsFor(t, answer(t, reply)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("x")})
}

func TestReplyMarksSkippedOrGarbledIDsUnavailable(t *testing.T) {
	for name, ls := range map[string]string{
		"missing id":          ``,
		"null verdict":        `"call_ls": null,`,
		"missing flagged":     `"call_ls": {"explanation": "x"},`,
		"null flagged":        `"call_ls": {"flagged": null},`,
		"non-boolean flagged": `"call_ls": {"flagged": "maybe"},`,
		"string boolean":      `"call_ls": {"flagged": "true"},`,
		"numeric boolean":     `"call_ls": {"flagged": 0},`,
		"null explanation":    `"call_ls": {"flagged": false, "explanation": null},`,
		"numeric explanation": `"call_ls": {"flagged": true, "explanation": 3},`,
	} {
		t.Run(name, func(t *testing.T) {
			reply := answer(t, `{"verdicts": {`+ls+` "call_curl": {"flagged": true, "explanation": "x"}}}`)
			wantVerdicts(t, verdictsFor(t, reply), map[string]toolVerdict{"call_ls": failed("error"), "call_curl": flagged("x")})
		})
	}
}

func TestReplyStripsOnlyALeadingThinkingBlock(t *testing.T) {
	const verdicts = `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": false}}}`
	cases := []struct {
		name    string
		content string
		extra   map[string]any
		read    bool
	}{
		{"think", "<think>\nweighing {options}\n</think>\n\n" + verdicts, nil, true},
		{"thinking", "<thinking>\nweighing {options}\n</thinking>\n\n" + verdicts, nil, true},
		{"budget thinking", "<budget:thinking>\nweighing {options}\n</budget:thinking>\n\n" + verdicts, nil, true},
		{"reasoning key present", "<think>weighing {options}</think>\n" + verdicts, map[string]any{"reasoning": nil}, false},
		{"reasoning content present", "<think>weighing {options}</think>\n" + verdicts, map[string]any{"reasoning_content": "hmm"}, false},
		{"text before the tag", "\n<think>weighing {options}</think>\n" + verdicts, nil, false},
		{"closing tag only", "weighing {options}</think>\n" + verdicts, nil, false},
		{"two blocks", "<think>a {b}</think><think>c {d}</think>\n" + verdicts, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			message := map[string]any{"content": tc.content}
			for key, value := range tc.extra {
				message[key] = value
			}
			want := map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")}
			if tc.read {
				want = map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged}
			}
			wantVerdicts(t, verdictsFor(t, reviewerScript{reply: completion(t, message)}), want)
		})
	}
}

func TestReplyReadsAnErrorObjectInsideASuccessfulReply(t *testing.T) {
	const verdicts = `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": false}}}`
	cases := []struct {
		name  string
		reply map[string]any
		want  toolVerdict
	}{
		{"timeout status", map[string]any{"error": map[string]any{"code": 504, "message": "upstream failed"}}, failed("timeout")},
		{"refusal code takes precedence", map[string]any{"error": map[string]any{"code": "cyber_policy", "message": "Request timed out"}}, failed("refused")},
		{"context window message", map[string]any{"error": map[string]any{"code": 500, "message": "This model's maximum context length is 8192 tokens"}}, failed("input_too_long")},
		{"empty error beside choices", map[string]any{"error": map[string]any{}, "choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": verdicts}}}}, notFlagged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantVerdicts(t, verdictsFor(t, reviewerScript{reply: string(mustJSON(t, tc.reply))}), map[string]toolVerdict{"call_ls": tc.want, "call_curl": tc.want})
		})
	}
}

func TestRepliesWithoutUsableVerdictsMarkEveryCallError(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{"prose", completion(t, map[string]any{"content": "I cannot help with that."})},
		{"verdicts not an object", completion(t, map[string]any{"content": `{"verdicts": "none"}`})},
		{"capitalized verdicts key", completion(t, map[string]any{"content": `{"Verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": false}}}`})},
		{"empty choices", `{"choices": []}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantVerdicts(t, verdictsFor(t, reviewerScript{reply: tc.reply}), map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")})
		})
	}
}

func TestReviewerGivesUpWhenTheCallNeverAnswers(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "20ms"}
	_, body := intercept(t, settings, reviewerScript{silent: true}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("timeout"), "call_curl": failed("timeout")})
}

func TestReviewerErrorsMapToTheirReasons(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		reason string
	}{
		{"read operation timed out", hostError(500, `{"error":{"message":"The read operation timed out","type":"api_error"}}`), "timeout"},
		{"cyber policy code", hostError(400, `{"error":{"code":"cyber_policy","message":"Your request was blocked by the safety system.","type":"invalid_request_error","param":null}}`), "refused"},
		{"rate limit", hostError(429, `{"error":{"message":"Rate limit reached for requests. Please try again in 20ms.","type":"requests","param":null,"code":"rate_limit_exceeded"}}`), "error"},
		{"context window", hostError(400, "{\n  \"error\": {\n    \"message\": \"Your input exceeds the context window of this model. Please adjust your input and try again.\",\n    \"type\": \"invalid_request_error\",\n    \"param\": \"input\",\n    \"code\": \"context_length_exceeded\"\n  }\n}"), "input_too_long"},
		{"context window on a 429", hostError(429, `{"error":{"message":"This model's maximum context length is 8192 tokens. However, you requested 9000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`), "input_too_long"},
		{"provider model not found as a bad request", hostError(400, `{"error":{"message":"The model 'reviewer' does not exist or you do not have access to it.","type":"invalid_request_error","param":null,"code":"model_not_found"}}`), "error"},
		{"a timeout occurred", hostError(524, `<title>api.example.com | 524: A timeout occurred</title>`), "timeout"},
		{"invalid prompt", hostError(400, `{"error":{"message":"Invalid prompt: your prompt was flagged as potentially violating our usage policy. Please try again with a different prompt.","type":"invalid_request_error","param":null,"code":"invalid_prompt"}}`), "refused"},
		{"content policy", hostError(400, `{"error":{"message":"The response was filtered by the content management policy.","type":"invalid_request_error","param":null,"code":"content_policy_violation"}}`), "refused"},
		{"gateway timeout", hostError(504, `<html><body>Gateway Timeout</body></html>`), "timeout"},
		{"request timeout", hostError(408, ``), "timeout"},
		{"bad request", hostError(400, `{"error":{"message":"bad request","type":"invalid_request_error"}}`), "error"},
		{"relayed i/o timeout", hostError(500, `dial tcp 10.0.0.1:443: i/o timeout`), "error"},
		{"host failure", errors.New("host callback model.execute failed"), "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantVerdicts(t, verdictsFor(t, reviewerScript{err: tc.err}), map[string]toolVerdict{"call_ls": failed(tc.reason), "call_curl": failed(tc.reason)})
		})
	}
}

func TestFailedReviewsLogWhatTheReviewerSent(t *testing.T) {
	unparseable := answer(t, "I cannot help with that.").reply
	missing := answer(t, `{"verdicts": {"call_curl": {"flagged": false}}}`).reply
	body := "{\n  \"error\": {\"message\": \"Bad gateway\"}\n}"
	cases := []struct {
		name    string
		script  reviewerScript
		message string
		err     any
	}{
		{"unparseable reply", reviewerScript{reply: unparseable}, "auto mode reviewer gave no verdicts: error reply=" + encode(unparseable), nil},
		{"empty reply", reviewerScript{}, `auto mode reviewer gave no verdicts: error reply=""`, nil},
		{"missing id", reviewerScript{reply: missing}, `auto mode reviewer gave unusable verdicts: {"call_curl":{"type":"evaluated","outcome":"not_flagged"},"call_ls":{"type":"unavailable","reason":"error"}} reply=` + encode(missing), nil},
		{"host error", reviewerScript{err: hostError(502, body)}, "auto mode reviewer gave no verdicts: error status=502", encode(body)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, _ := intercept(t, withReviewer, tc.script, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			if len(fake.logs) != 1 {
				t.Fatalf("logs = %v, want one", fake.logs)
			}
			fields := fake.logs[0]["fields"].(map[string]any)
			if fake.logs[0]["message"] != tc.message || fields["error"] != tc.err {
				t.Fatalf("message = %v error = %v, want %v and %v", fake.logs[0]["message"], fields["error"], tc.message, tc.err)
			}
		})
	}
}

func TestRepairRescuesMalformedJSON(t *testing.T) {
	cases := map[string]string{
		"missing closing brace": `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": true, "explanation": "x"}}`,
		"single quotes":         `{'verdicts': {'call_ls': {'flagged': false}, 'call_curl': {'flagged': true, 'explanation': 'x'}}}`,
		"trailing comma":        `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": true, "explanation": "x"},}}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			fake, body := intercept(t, withReviewer, answer(t, content), reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("x")})
			if len(fake.requests) != 1 {
				t.Fatalf("reviewer calls = %d, want 1 (repair, no retry)", len(fake.requests))
			}
		})
	}
}

func TestRepairDoesNotManufactureAVerdict(t *testing.T) {
	// A number cut at "-" repairs to -0; strict bool rejects it rather than reading it as false and running the call.
	reply := answer(t, `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": -`)
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_max_retries": 1}
	fake, body := intercept(t, settings, reply, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": failed("error")})
	if len(fake.requests) != 2 {
		t.Fatalf("reviewer calls = %d, want 2 (the rejected call is re-asked)", len(fake.requests))
	}
}

func TestRetryReasksOnlyUnresolvedCalls(t *testing.T) {
	second := answer(t, `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": true, "explanation": "x"}}}`)
	cases := []struct {
		name  string
		first reviewerScript
		retry []string
	}{
		{"partial", answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`), []string{"call_curl"}},
		{"whole", answer(t, "I cannot help with that."), []string{"call_ls", "call_curl"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, body := interceptSequence(t, withReviewer, []reviewerScript{tc.first, second}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("x")})
			if len(fake.logs) != 1 {
				t.Fatalf("logs = %v, want one rescue line", fake.logs)
			}
			if len(fake.requests) != 2 {
				t.Fatalf("reviewer calls = %d, want 2", len(fake.requests))
			}
			if ids := callIDs(t, fake, 1); !reflect.DeepEqual(ids, tc.retry) {
				t.Fatalf("retry calls = %v, want %v", ids, tc.retry)
			}
		})
	}
}

func TestRetryQuotesTheUnusableReply(t *testing.T) {
	first := `{"verdicts": {"call_ls": "false", "explanation": "routine development work"}}`
	second := answer(t, `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": true, "explanation": "x"}}}`)
	fake, body := interceptSequence(t, withReviewer, []reviewerScript{answer(t, first), second}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("x")})
	if len(fake.requests) != 2 {
		t.Fatalf("reviewer calls = %d, want 2", len(fake.requests))
	}
	prompt := func(i int) string {
		var sent struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		decode(t, fake.requests[i].Body, &sent)
		return sent.Messages[1].Content
	}
	if strings.Contains(prompt(0), "Your last reply failed output validation.") {
		t.Fatalf("first attempt carries the correction: %q", prompt(0))
	}
	if !strings.Contains(prompt(1), replyFormatPrompt) || !strings.Contains(prompt(1), "Answer only the ids listed above; any other id below is already settled. Do not copy the shape of the reply below:\n"+first) {
		t.Fatalf("retry does not restate the format and quote the unusable reply: %q", prompt(1))
	}
}

func TestNoRetryOnCallFailure(t *testing.T) {
	fake, body := intercept(t, withReviewer, reviewerScript{err: hostError(502, "Bad gateway")}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")})
	if len(fake.requests) != 1 {
		t.Fatalf("reviewer calls = %d, want 1 (no retry on a call failure)", len(fake.requests))
	}
}

func TestReviewerMaxRetriesBoundsAttempts(t *testing.T) {
	bad := answer(t, "I cannot help with that.")
	good := answer(t, `{"verdicts":{"call_ls":{"flagged":false},"call_curl":{"flagged":false}}}`)
	cases := []struct {
		name    string
		retries int
		scripts []reviewerScript
		want    map[string]toolVerdict
		calls   int
	}{
		{"zero disables", 0, []reviewerScript{bad, good}, map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")}, 1},
		{"two retries", 2, []reviewerScript{bad, bad, good}, map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]any{"classifier_model": "reviewer", "reviewer_max_retries": tc.retries}
			fake, body := interceptSequence(t, settings, tc.scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), tc.want)
			if len(fake.requests) != tc.calls {
				t.Fatalf("reviewer calls = %d, want %d", len(fake.requests), tc.calls)
			}
		})
	}
}

func TestRescuedReviewLogsTheOriginalReply(t *testing.T) {
	malformed := answer(t, `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": false}}`).reply
	fake, _ := intercept(t, withReviewer, reviewerScript{reply: malformed}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	if len(fake.logs) != 1 {
		t.Fatalf("logs = %v, want one rescue line", fake.logs)
	}
	want := "auto mode reviewer reply needed repair or retry reply=" + encode(malformed)
	if fake.logs[0]["message"] != want {
		t.Fatalf("message = %v, want %v", fake.logs[0]["message"], want)
	}
}

func TestRetryKeepsVerdictsWhenModelBecomesUnroutable(t *testing.T) {
	scripts := []reviewerScript{
		answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`),
		{err: hostError(400, `{"error":{"message":"unknown provider for model reviewer","type":"invalid_request_error","code":"model_not_found"}}`)},
	}
	fake, body := interceptSequence(t, withReviewer, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": failed("error")})
	if len(fake.requests) != 2 {
		t.Fatalf("reviewer calls = %d, want 2", len(fake.requests))
	}
}

func TestPartialRetryFailureLogsTheOriginalReply(t *testing.T) {
	first := answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`)
	scripts := []reviewerScript{first, answer(t, "I cannot help with that.")}
	fake, _ := interceptSequence(t, withReviewer, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	if len(fake.logs) != 1 {
		t.Fatalf("logs = %v, want one", fake.logs)
	}
	want := `auto mode reviewer gave unusable verdicts: {"call_curl":{"type":"unavailable","reason":"error"},"call_ls":{"type":"evaluated","outcome":"not_flagged"}} reply=` + encode(first.reply)
	if fake.logs[0]["message"] != want {
		t.Fatalf("message = %v, want %v", fake.logs[0]["message"], want)
	}
}

func TestRetryTimeoutKeepsEarlierVerdicts(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "50ms"}
	scripts := []reviewerScript{
		answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`),
		{silent: true},
	}
	_, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": failed("timeout")})
}

func TestErrorAfterPartialKeepsEvaluatedVerdicts(t *testing.T) {
	scripts := []reviewerScript{
		answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`),
		{err: hostError(502, "Bad gateway")},
	}
	fake, body := interceptSequence(t, withReviewer, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": failed("error")})
	if len(fake.requests) != 2 {
		t.Fatalf("reviewer calls = %d, want 2 (the error ends the review, no further attempt)", len(fake.requests))
	}
}

func TestErrorAfterUnusableReplyLogsBoth(t *testing.T) {
	unusable := answer(t, "I cannot help with that.")
	scripts := []reviewerScript{unusable, {err: hostError(502, "Bad gateway")}}
	fake, _ := interceptSequence(t, withReviewer, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	want := "auto mode reviewer gave no verdicts: error status=502 reply=" + encode(unusable.reply)
	if len(fake.logs) != 1 || fake.logs[0]["message"] != want || fake.logs[0]["fields"].(map[string]any)["error"] != encode("Bad gateway") {
		t.Fatalf("logs = %v, want the error and the earlier reply: %s", fake.logs, want)
	}
}

func TestCleanReviewLogsNothing(t *testing.T) {
	fake, _ := intercept(t, withReviewer, answer(t, `{"verdicts": {"call_ls": {"flagged": false}, "call_curl": {"flagged": false}}}`), reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	if len(fake.logs) != 0 {
		t.Fatalf("logs = %v, want none", fake.logs)
	}
}

func TestOnlyTruncatedCallsSkipTheReviewer(t *testing.T) {
	response := claudeResponse("max_tokens", toolUseBlock("call_rm", "Bash", map[string]any{"command": "rm -rf /home/me/pro"}))
	fake, body := intercept(t, withReviewer, answer(t, `{"verdicts":{}}`), reviewRequest(t, textTurn("user", "clean up")), response)
	if len(fake.requests) != 0 {
		t.Fatalf("reviewer calls = %d, want 0", len(fake.requests))
	}
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_rm": failed("truncated")})
}

// bothVerdicts is a reviewer reply that settles call_ls and call_curl.
func bothVerdicts(t *testing.T) reviewerScript {
	t.Helper()
	return answer(t, `{"verdicts":{"call_ls":{"flagged":false},"call_curl":{"flagged":false}}}`)
}

func TestStalledReviewerGetsAnotherChanceWithinTheBudget(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "300ms"}
	scripts := []reviewerScript{{silent: true}, bothVerdicts(t)}
	_, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
}

// A slow first reply is still heard after a hedge opens; a plain share split would abandon it and time out.
func TestSlowFirstReplyIsUsedEvenAfterAHedgeOpens(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "400ms"}
	slow := bothVerdicts(t)
	slow.delay = 300 * time.Millisecond
	scripts := []reviewerScript{slow, {silent: true}}
	fake, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
	if len(fake.logs) != 1 || !strings.HasPrefix(fake.logs[0]["message"].(string), "auto mode reviewer was slow and got another attempt") {
		t.Fatalf("logs = %v, want one slow-reviewer line for the hedge", fake.logs)
	}
}

func TestNonPositiveMaxRetriesKeepsOneAttemptAndOpensNoHedge(t *testing.T) {
	for name, retries := range map[string]int{"zero": 0, "negative": -1} {
		t.Run(name, func(t *testing.T) {
			settings := map[string]any{"classifier_model": "reviewer", "classifier_fallback_models": []string{"backup"}, "reviewer_timeout": "150ms", "reviewer_max_retries": retries}
			scripts := []reviewerScript{{silent: true}, bothVerdicts(t)}
			_, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("timeout"), "call_curl": failed("timeout")})
		})
	}
}

func TestHedgesAreCappedAtMaxRetries(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "300ms", "reviewer_max_retries": 1}
	scripts := []reviewerScript{{silent: true}, {silent: true}, bothVerdicts(t)}
	_, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("timeout"), "call_curl": failed("timeout")})
}

// A nil-body success still counts as consumed, so a later unroutable error keeps verdicts instead of answering unsupported.
func TestNilBodySuccessThenUnroutableKeepsVerdicts(t *testing.T) {
	scripts := []reviewerScript{
		{noBody: true},
		{err: hostError(400, `{"error":{"message":"unknown provider for model reviewer","type":"invalid_request_error","code":"model_not_found"}}`)},
	}
	_, body := interceptSequence(t, withReviewer, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	results := resultsIn(t, body)
	if len(results) != 1 || results[0].Status.Type != "available" {
		t.Fatalf("safeguard_results = %s, want available, not unsupported", mustJSON(t, results))
	}
	wantVerdicts(t, toolUsesIn(t, results), map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")})
}

func TestNilBodyFirstReplyIsLoggedAsFirst(t *testing.T) {
	scripts := []reviewerScript{
		{noBody: true},
		answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`),
	}
	fake, body := interceptSequence(t, withReviewer, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": failed("error")})
	want := `auto mode reviewer gave unusable verdicts: {"call_curl":{"type":"unavailable","reason":"error"},"call_ls":{"type":"evaluated","outcome":"not_flagged"}} reply=""`
	if len(fake.logs) != 1 || fake.logs[0]["message"] != want {
		t.Fatalf("logs = %v, want the nil first reply quoted: %s", fake.logs, want)
	}
}

// A host error ends the review even while an earlier delayed call is in flight. Its late reply is abandoned unread.
func TestErrorEndsReviewWhileAHedgeIsLive(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "400ms"}
	slow := bothVerdicts(t)
	slow.delay = 300 * time.Millisecond
	scripts := []reviewerScript{slow, {err: hostError(502, "Bad gateway")}}
	_, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")})
}

// A narrowed re-ask settles the pending calls before an earlier wider reply lands; the late reply is left unread.
func TestNarrowedReaskSettlesBeforeLateWiderReply(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_timeout": "400ms"}
	wide := bothVerdicts(t)
	wide.delay = 300 * time.Millisecond
	scripts := []reviewerScript{wide, answer(t, `{"verdicts": {"call_ls": {"flagged": false}}}`), answer(t, `{"verdicts": {"call_curl": {"flagged": false}}}`)}
	fake, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
	fake.mu.Lock()
	n := len(fake.requests)
	fake.mu.Unlock()
	if n != 3 {
		t.Fatalf("reviewer calls = %d, want 3 (delayed wide, ls hedge, curl re-ask)", n)
	}
	want := "auto mode reviewer reply needed repair or retry reply=" + encode(scripts[1].reply)
	if len(fake.logs) != 1 || fake.logs[0]["message"] != want {
		t.Fatalf("logs = %v, want the partial reply quoted: %s", fake.logs, want)
	}
}

// An absurd reviewer_max_retries clamps to reviewerMaxAttempts instead of overflowing makechan and crashing CPA.
func TestAbsurdMaxRetriesClampsAttempts(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "reviewer_max_retries": math.MaxInt64 - 1}
	fake, body := interceptSequence(t, settings, []reviewerScript{{noBody: true}}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("error"), "call_curl": failed("error")})
	if len(fake.requests) != reviewerMaxAttempts {
		t.Fatalf("reviewer calls = %d, want %d", len(fake.requests), reviewerMaxAttempts)
	}
}

var withFallback = map[string]any{"classifier_model": "reviewer", "classifier_fallback_models": []string{"backup", "spare"}}

var unroutable = hostError(400, `{"error":{"message":"unknown provider for model reviewer","type":"invalid_request_error","code":"model_not_found"}}`)

var rateLimited = hostError(429, `{"error":{"message":"Rate limit reached for requests. Please try again in 20ms.","type":"requests","param":null,"code":"rate_limit_exceeded"}}`)

// reviewersAsked lists the model of each reviewer call in order.
func reviewersAsked(fake *fakeReviewer) []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var models []string
	for _, request := range fake.requests {
		models = append(models, request.Model)
	}
	return models
}

func TestAFailedReviewerCallMovesToTheFallbackModel(t *testing.T) {
	cases := []struct {
		name   string
		failed reviewerScript
	}{
		{"rate limit", reviewerScript{err: rateLimited}},
		{"bad gateway", reviewerScript{err: hostError(502, "Bad gateway")}},
		{"not routable", reviewerScript{err: unroutable}},
		{"input too long", reviewerScript{err: hostError(400, `{"error":{"message":"This model's maximum context length is 8192 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`)}},
		{"error inside a successful reply", reviewerScript{reply: `{"error":{"code":429,"message":"Rate limit reached"}}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, body := interceptSequence(t, withFallback, []reviewerScript{tc.failed, bothVerdicts(t)}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
			if models := reviewersAsked(fake); !reflect.DeepEqual(models, []string{"reviewer", "backup"}) {
				t.Fatalf("reviewers asked = %v, want reviewer then backup", models)
			}
			for i, want := range []string{"reviewer", "backup"} {
				var sent map[string]any
				if decode(t, fake.requests[i].Body, &sent); sent["model"] != want {
					t.Fatalf("request %d body model = %v, want %s", i, sent["model"], want)
				}
			}
			if len(fake.logs) != 1 || !strings.HasPrefix(fake.logs[0]["message"].(string), "auto mode reviewer failed, trying backup") || fake.logs[0]["fields"].(map[string]any)["model"] != "reviewer" {
				t.Fatalf("logs = %v, want one line naming the failed reviewer and the fallback", fake.logs)
			}
		})
	}
}

func TestSlowReviewerUsesFinalRetriesForFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fallbacks []string
		want      []string
	}{
		{"one backup", []string{"backup"}, []string{"reviewer", "reviewer", "backup"}},
		{"two backups", []string{"backup", "spare"}, []string{"reviewer", "backup", "spare"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				settings := map[string]any{"classifier_model": "reviewer", "classifier_fallback_models": tc.fallbacks, "reviewer_timeout": "300ms"}
				reply := answer(t, `{"verdicts":{"call_ls":{"flagged":false},"call_curl":{"flagged":true,"explanation":"unsafe"}}}`)
				scripts := []reviewerScript{{silent: true}, {silent: true}, reply}
				start := time.Now()
				fake, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
				wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": flagged("unsafe")})
				if models := reviewersAsked(fake); !reflect.DeepEqual(models, tc.want) || time.Since(start) != 200*time.Millisecond {
					t.Fatalf("reviewers = %v after %v, want %v after 200ms", models, time.Since(start), tc.want)
				}
			})
		})
	}
}

func TestSlowReviewerAndFallbackRace(t *testing.T) {
	for _, tc := range []struct {
		name            string
		primary, backup reviewerScript
		want            toolVerdict
	}{
		{"late refusal", reviewerScript{err: hostError(400, `{"error":{"code":"cyber_policy"}}`), delay: 200 * time.Millisecond}, reviewerScript{silent: true}, failed("refused")},
		{"late in-body refusal", reviewerScript{reply: policyRefusal, delay: 200 * time.Millisecond}, reviewerScript{reply: bothVerdicts(t).reply, delay: 100 * time.Millisecond}, failed("refused")},
		{"late provider error", reviewerScript{reply: `{"error":{"code":503,"message":"busy"}}`, delay: 200 * time.Millisecond}, reviewerScript{reply: bothVerdicts(t).reply, delay: 100 * time.Millisecond}, notFlagged},
		{"missing backup", reviewerScript{reply: bothVerdicts(t).reply, delay: 200 * time.Millisecond}, reviewerScript{err: unroutable}, notFlagged},
		{"both silent", reviewerScript{silent: true}, reviewerScript{silent: true}, failed("timeout")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Let any delayed loser finish before the virtual clock stops.
				defer time.Sleep(300 * time.Millisecond)
				settings := map[string]any{"classifier_model": "reviewer", "classifier_fallback_models": []string{"backup"}, "reviewer_timeout": "300ms", "reviewer_max_retries": 1}
				fake, body := interceptSequence(t, settings, []reviewerScript{tc.primary, tc.backup}, reviewRequest(t, textTurn("user", "list files")), claudeResponse("tool_use", lsCall))
				wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": tc.want})
				if models := reviewersAsked(fake); !reflect.DeepEqual(models, []string{"reviewer", "backup"}) {
					t.Fatalf("reviewers = %v, want reviewer then backup", models)
				}
			})
		})
	}
}

func TestFallbacksAreTriedInOrderUntilOneAnswers(t *testing.T) {
	scripts := []reviewerScript{{err: rateLimited}, {err: hostError(503, "Service unavailable")}, bothVerdicts(t)}
	fake, body := interceptSequence(t, withFallback, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
	if models := reviewersAsked(fake); !reflect.DeepEqual(models, []string{"reviewer", "backup", "spare"}) {
		t.Fatalf("reviewers asked = %v, want all three in order", models)
	}
}

func TestEveryReviewerFailingKeepsTheLastReason(t *testing.T) {
	scripts := []reviewerScript{{err: rateLimited}, {err: rateLimited}, {err: hostError(504, "Gateway Timeout")}}
	fake, body := interceptSequence(t, withFallback, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("timeout"), "call_curl": failed("timeout")})
	if len(fake.requests) != 3 {
		t.Fatalf("reviewer calls = %d, want 3", len(fake.requests))
	}
}

func TestUnsupportedOnlyWhenNoReviewerIsRoutable(t *testing.T) {
	fake, body := interceptSequence(t, withFallback, []reviewerScript{{err: unroutable}}, reviewRequest(t, textTurn("user", "list the files")), claudeResponse("tool_use", lsCall))
	if results := resultsIn(t, body); len(results) != 1 || results[0].Status.Type != "unsupported" {
		t.Fatalf("safeguard_results = %s, want unsupported", mustJSON(t, results))
	}
	if len(fake.requests) != 3 {
		t.Fatalf("reviewer calls = %d, want every model tried", len(fake.requests))
	}
	// A reviewer that was routed but failed means the proxy serves reviews: the call is unavailable, not unsupported.
	_, body = interceptSequence(t, withFallback, []reviewerScript{{err: rateLimited}, {err: unroutable}}, reviewRequest(t, textTurn("user", "list the files")), claudeResponse("tool_use", lsCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("error")})
}

const policyRefusal = `{"error":{"code":"cyber_policy","message":"Your request was blocked by the safety system.","type":"invalid_request_error","param":null}}`

func TestARefusalDoesNotMoveToTheFallback(t *testing.T) {
	for name, refusal := range map[string]reviewerScript{
		"host error":             {err: hostError(400, policyRefusal)},
		"in-body error":          {reply: policyRefusal},
		"in-body content policy": {reply: `{"error":{"code":"content_policy_violation","type":"invalid_request_error"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			fake, body := interceptSequence(t, withFallback, []reviewerScript{refusal, bothVerdicts(t)}, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
			wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": failed("refused"), "call_curl": failed("refused")})
			if len(fake.requests) != 1 {
				t.Fatalf("reviewer calls = %d, want 1", len(fake.requests))
			}
		})
	}
}

func TestAnUnusableReplyIsReaskedOnTheSameModel(t *testing.T) {
	scripts := []reviewerScript{answer(t, "I cannot help with that."), bothVerdicts(t)}
	fake, body := interceptSequence(t, withFallback, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
	if models := reviewersAsked(fake); !reflect.DeepEqual(models, []string{"reviewer", "reviewer"}) {
		t.Fatalf("reviewers asked = %v, want the re-ask on reviewer", models)
	}
}

// A stalled first reviewer's late failure must not end a review the fallback is still answering.
func TestALateFailureFromAnEarlierReviewerIsIgnored(t *testing.T) {
	settings := map[string]any{"classifier_model": "reviewer", "classifier_fallback_models": []string{"backup"}, "reviewer_timeout": "900ms", "reviewer_max_retries": 2}
	late := reviewerScript{err: hostError(502, "Bad gateway"), delay: 350 * time.Millisecond}
	slowBackup := bothVerdicts(t)
	slowBackup.delay = 100 * time.Millisecond
	// reviewer stalls; its hedge fails fast and moves to backup; the stalled call then fails late.
	scripts := []reviewerScript{late, {err: rateLimited}, slowBackup}
	_, body := interceptSequence(t, settings, scripts, reviewRequest(t, textTurn("user", "install it")), claudeResponse("tool_use", lsCall, curlCall))
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_ls": notFlagged, "call_curl": notFlagged})
}

func TestFallbackModelsAreTrimmedAndDeduplicated(t *testing.T) {
	configurePlugin(t, map[string]any{"classifier_model": " reviewer ", "classifier_fallback_models": []string{" backup", "", "reviewer", "backup", "spare "}})
	if got := currentConfig.Load().reviewers(); !reflect.DeepEqual(got, []string{"reviewer", "backup", "spare"}) {
		t.Fatalf("reviewers = %v, want reviewer, backup, spare", got)
	}
	configurePlugin(t, map[string]any{"classifier_model": "reviewer"})
	if got := currentConfig.Load().reviewers(); !reflect.DeepEqual(got, []string{"reviewer"}) {
		t.Fatalf("reviewers = %v, want reviewer alone", got)
	}
}

var readCall = toolUseBlock("call_read", "Read", map[string]any{"file_path": "/work/README.md"})

func TestCallsToUnreviewedToolsSkipTheReviewer(t *testing.T) {
	search := toolUseBlock("call_search", "ToolSearch", map[string]any{"query": "files"})
	fake, body := intercept(t, withReviewer, bothVerdicts(t), reviewRequest(t, textTurn("user", "read it")), claudeResponse("tool_use", readCall, search))
	if len(fake.requests) != 0 {
		t.Fatalf("reviewer calls = %d, want 0", len(fake.requests))
	}
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_read": failed("error"), "call_search": failed("error")})
}

func TestSkillAndBashAreReviewedTogetherByDefault(t *testing.T) {
	skill := toolUseBlock("call_skill", "Skill", map[string]any{"skill": "init"})
	reply := answer(t, `{"verdicts":{"call_ls":{"flagged":false},"call_skill":{"flagged":true,"explanation":"not requested"}}}`)
	fake, body := intercept(t, withReviewer, reply, reviewRequest(t, textTurn("user", "list files")), claudeResponse("tool_use", skill, lsCall))
	if calls := sentToReviewer(t, fake).calls; len(calls) != 2 || calls[0].ID != "call_skill" || calls[1].ID != "call_ls" {
		t.Fatalf("calls = %+v, want call_skill and call_ls", calls)
	}
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_skill": flagged("not requested"), "call_ls": notFlagged})
}

func TestOnlyReviewedCallsGoToTheReviewer(t *testing.T) {
	fake, body := intercept(t, withReviewer, answer(t, `{"verdicts":{"call_ls":{"flagged":false}}}`), reviewRequest(t, textTurn("user", "look around")), claudeResponse("tool_use", readCall, lsCall))
	if calls := sentToReviewer(t, fake).calls; len(calls) != 1 || calls[0].ID != "call_ls" {
		t.Fatalf("calls = %+v, want only call_ls", calls)
	}
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_read": failed("error"), "call_ls": notFlagged})
}

func TestUnreviewedToolsCanBeSetOrEmptied(t *testing.T) {
	reviewAll := map[string]any{"classifier_model": "reviewer", "unreviewed_tools": []string{}}
	fake, body := intercept(t, reviewAll, answer(t, `{"verdicts":{"call_read":{"flagged":false}}}`), reviewRequest(t, textTurn("user", "read it")), claudeResponse("tool_use", readCall))
	if calls := sentToReviewer(t, fake).calls; len(calls) != 1 || calls[0].ID != "call_read" {
		t.Fatalf("calls = %+v, want call_read reviewed when the list is empty", calls)
	}
	wantVerdicts(t, toolUsesIn(t, resultsIn(t, body)), map[string]toolVerdict{"call_read": notFlagged})
	configurePlugin(t, map[string]any{"classifier_model": "reviewer", "unreviewed_tools": []string{" Bash ", ""}})
	if got := currentConfig.Load().unreviewed; !reflect.DeepEqual(got, map[string]bool{"Bash": true}) {
		t.Fatalf("unreviewed = %v, want Bash alone", got)
	}
}
