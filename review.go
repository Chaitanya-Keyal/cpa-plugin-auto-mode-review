package main

import (
	"cmp"
	"errors"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/kaptinlin/jsonrepair"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	reviewerMaxTokens = 4096
	// reviewerMaxAttempts bounds makechan and request fan-out from unvalidated reviewer_max_retries.
	reviewerMaxAttempts = 8
)

var (
	errTimeout    = errors.New("reviewer gave no answer in time")
	thinkingBlock = regexp.MustCompile(`(?s)^<(?:think|thinking|budget:thinking)>.*?</(?:think|thinking|budget:thinking)>`)
	bare429       = regexp.MustCompile(`\b429\b`)
	rateLimit     = regexp.MustCompile(`rate[\s_\-]*limit`)
)

type providerError struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

type verdict struct {
	Type        string  `json:"type"`
	Outcome     string  `json:"outcome,omitempty"`
	Explanation *string `json:"explanation,omitempty"`
	Reason      string  `json:"reason,omitempty"`
}

// review is what the reviewer is told about one request, rendered when the request is seen.
type review struct {
	cfg        *pluginConfig
	context    string
	transcript string
}

// newReview returns nil unless the request asks for a dangerous_tool_use review and a reviewer model is set.
func newReview(originalRequest []byte) *review {
	cfg := currentConfig.Load()
	if cfg == nil || cfg.ClassifierModel == "" || !ojson.GetBytes(originalRequest, "safeguards").Exists() {
		return nil
	}
	var request struct {
		Messages   []claudeMessage `json:"messages"`
		Safeguards []struct {
			Type              string          `json:"type"`
			ClassifierContext json.RawMessage `json:"classifier_context"`
		} `json:"safeguards"`
	}
	if json.Unmarshal(originalRequest, &request) != nil {
		return nil
	}
	for _, entry := range request.Safeguards {
		if entry.Type == "dangerous_tool_use" {
			return &review{cfg: cfg, context: renderContext(entry.ClassifierContext), transcript: renderTranscript(request.Messages, cfg)}
		}
	}
	return nil
}

// results returns the safeguard_results array; truncated calls and calls to unreviewed tools are never
// reviewed. An unreviewed call is answered unavailable rather than approved, so a Claude Code that
// starts using that verdict refuses the call instead of running it unchecked.
func (r *review) results(uses []*toolUse, callbackID string) string {
	var complete []*toolUse
	for _, use := range uses {
		if !use.truncated && !r.cfg.unreviewed[use.Name] {
			complete = append(complete, use)
		}
	}
	verdicts := map[string]verdict{}
	if len(complete) > 0 {
		var served bool
		if verdicts, served = r.verdicts(complete, callbackID); !served {
			return encode([]any{map[string]any{"type": "dangerous_tool_use", "status": map[string]string{"type": "unsupported"}}})
		}
	}
	toolUses := map[string]verdict{}
	for _, use := range uses {
		toolUses[use.ID] = verdicts[use.ID]
		if use.truncated {
			toolUses[use.ID] = unavailable("truncated")
		} else if r.cfg.unreviewed[use.Name] {
			toolUses[use.ID] = unavailable("error")
		}
	}
	return encode([]any{map[string]any{"type": "dangerous_tool_use", "status": map[string]any{"type": "available", "tool_uses": toolUses}}})
}

// verdicts asks the reviewer about the complete calls; served is false when CPA cannot route any reviewer model.
// Attempts race within one budget; verdicts read by id, so any reply settles the pending set and a late wider reply is safe.
// Errors advance immediately; slow calls use the last timed retries for backups. Refusals stop the review.
func (r *review) verdicts(uses []*toolUse, callbackID string) (map[string]verdict, bool) {
	deadline := time.Now().Add(r.cfg.ReviewerTimeout)
	models := r.cfg.reviewers()
	current := 0
	// routed is set once a reviewer failed for a reason other than a missing route.
	routed := false
	slowFallback := false
	maxRetries := defaultReviewerMaxRetries
	if r.cfg.ReviewerMaxRetries != nil {
		maxRetries = *r.cfg.ReviewerMaxRetries
	}
	// Clamp before the increment so an absurd maxRetries cannot overflow.
	attempts := min(max(maxRetries, 0), reviewerMaxAttempts-1) + 1
	out := map[string]verdict{}
	pending := uses
	prevText := ""
	// Buffered so a call left running after the review ends can still deliver and exit without blocking;
	// each move to a fallback model on error adds one opening.
	done := make(chan reviewOutcome, attempts+len(models)-1)
	opened, live := 0, 0
	var firstReply, lastReply []byte
	var lastErr error
	reason := ""
	// A successful reply can carry a nil body, so consumed is tracked apart from firstReply.
	rescued, consumed := false, false
	open := func() {
		index, model := current, models[current]
		body := r.requestBody(model, pending, prevText)
		// Capture so a late worker never reads callHost after it is swapped.
		host := callHost
		opened++
		live++
		go func() {
			o := r.callOnce(host, model, body, callbackID)
			o.model = index
			done <- o
		}()
	}
	// Both host errors and errors inside a successful response can arrive late.
	// Only a refusal from an earlier reviewer should interrupt its backup.
	waitAfterFailure := func(o reviewOutcome, failure string) bool {
		if o.model != current && failure != "refused" {
			return true
		}
		if o.err != nil {
			lastErr = o.err
		}
		if failure == "refused" {
			return false
		}
		if current+1 >= len(models) {
			// A failed speculative backup shouldn't cut short a slow primary.
			return slowFallback && live > 0
		}
		logWarning(callbackID, "auto mode reviewer failed, trying "+models[current+1]+": "+cmp.Or(failure, "not served by this proxy"), models[current], o.err, o.body)
		routed = routed || failure != ""
		current++
		attempts++
		open()
		return true
	}
	open()
loop:
	for {
		left := time.Until(deadline)
		if left <= 0 {
			reason, lastErr = "timeout", errTimeout
			break
		}
		if live == 0 && opened == attempts {
			reason = "error"
			break
		}
		// Split what is left across the attempts still available.
		share := left / time.Duration(attempts-opened+1)
		select {
		case o := <-done:
			live--
			if o.err != nil {
				failure := failureReason(o.err)
				if waitAfterFailure(o, failure) {
					continue
				}
				// A slow primary is not evidence of a missing route.
				if failure == "" && !consumed && !routed && !slowFallback {
					logWarning(callbackID, "auto mode reviewer is not served by this proxy", models[current], o.err, nil)
					return nil, false
				}
				// A missing route after another reviewer was reached is an error for the calls still pending.
				reason = cmp.Or(failure, "error")
				break loop
			}
			if !consumed {
				firstReply = o.body
			}
			consumed = true
			lastReply = o.body
			text, callReason := replyText(o.body)
			if callReason != "" {
				if waitAfterFailure(o, callReason) {
					continue
				}
				reason = callReason
				break loop
			}
			verdicts, repaired := parseVerdicts(text)
			rescued = rescued || repaired
			var next []*toolUse
			for _, use := range pending {
				out[use.ID] = verdictFor(verdicts[use.ID])
				if out[use.ID].Type != "evaluated" {
					next = append(next, use)
				}
			}
			if len(next) == 0 {
				break loop
			}
			pending, prevText = next, text
			rescued = true
			if opened < attempts {
				open()
			}
		case <-time.After(share):
			if opened >= attempts || !time.Now().Before(deadline) {
				continue
			}
			// Spend the last timed retries on distinct backups, in order, without
			// adding requests or extending the deadline. Earlier calls still race.
			if attempts-opened <= len(models)-current-1 {
				logWarning(callbackID, "auto mode reviewer was slow, trying "+models[current+1], models[current], nil, nil)
				current++
				slowFallback = true
			}
			open()
		}
	}
	// A failure reason fills the still-pending calls; the other exits keep what is already filled.
	if reason != "" {
		for _, use := range pending {
			out[use.ID] = unavailable(reason)
		}
	}
	evaluated := 0
	for _, use := range uses {
		if out[use.ID].Type == "evaluated" {
			evaluated++
		}
	}
	switch {
	case evaluated == 0:
		if reason == "" {
			reason = "error"
		}
		logWarning(callbackID, "auto mode reviewer gave no verdicts: "+reason, models[current], lastErr, lastReply)
	case evaluated < len(uses):
		logWarning(callbackID, "auto mode reviewer gave unusable verdicts: "+encode(out), models[current], nil, firstReply)
	case rescued:
		logWarning(callbackID, "auto mode reviewer reply needed repair or retry", models[current], nil, firstReply)
	// Timed fallbacks already logged the slow reviewer when they opened.
	case !slowFallback && opened > 1+current:
		logWarning(callbackID, "auto mode reviewer was slow and got another attempt", models[current], nil, firstReply)
	}
	return out, true
}

// parseVerdicts reads the verdicts object, repairing malformed JSON once when the strict parse fails.
func parseVerdicts(text string) (map[string]json.RawMessage, bool) {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	var parsed map[string]json.RawMessage
	repaired := false
	if start < 0 || end <= start || json.Unmarshal([]byte(text[start:end+1]), &parsed) != nil {
		fixed, err := jsonrepair.Repair(text)
		if err != nil || json.Unmarshal([]byte(fixed), &parsed) != nil {
			return nil, false
		}
		repaired = true
	}
	var verdicts map[string]json.RawMessage
	if json.Unmarshal(parsed["verdicts"], &verdicts) != nil {
		return nil, repaired
	}
	return verdicts, repaired
}

type reviewOutcome struct {
	body  []byte
	err   error
	model int // index into the reviewer list
}

// requestBody renders the reviewer request for the pending calls, quoting the last unusable reply on a re-ask.
func (r *review) requestBody(model string, uses []*toolUse, prevText string) []byte {
	system := policyPrompt + "\n\n" + replyFormatPrompt
	if r.cfg.ClassifierPrompt != "" {
		system = r.cfg.ClassifierPrompt + "\n\n" + replyFormatPrompt
	}
	user := "Agent environment:\n" + r.context + "\n\nConversation so far, one JSON line per turn:\n" + r.transcript +
		"\n\nTool calls to classify:\n" + encode(uses)
	if prevText != "" {
		user += "\n\nYour last reply failed output validation.\n" + replyFormatPrompt +
			"\nAnswer only the ids listed above; any other id below is already settled. Do not copy the shape of the reply below:\n" + prevText
	}
	return []byte(encode(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
		"max_tokens": reviewerMaxTokens,
	}))
}

// host.model has no cancel; a call left running after the review ends finishes on its own.
func (r *review) callOnce(host func(string, any) (json.RawMessage, error), model string, body []byte, callbackID string) reviewOutcome {
	raw, errCall := host(pluginabi.MethodHostModelExecute, struct {
		pluginapi.HostModelExecutionRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}{pluginapi.HostModelExecutionRequest{EntryProtocol: "openai", ExitProtocol: "openai", Model: model, Body: body}, callbackID})
	var resp pluginapi.HostModelExecutionResponse
	if errCall == nil {
		errCall = json.Unmarshal(raw, &resp)
	}
	return reviewOutcome{body: resp.Body, err: errCall}
}

// replyText is the first choice's content without a leading thinking block, or the reason for an error the
// provider put in a successful response.
func replyText(reply []byte) (string, string) {
	var parsed struct {
		Choices []struct {
			Message map[string]json.RawMessage `json:"message"`
		} `json:"choices"`
		Error *providerError `json:"error"`
	}
	if json.Unmarshal(reply, &parsed) != nil {
		return "", ""
	}
	if e := parsed.Error; e != nil && (e.Message != "" || present(e.Code)) {
		var status int
		var code string
		if json.Unmarshal(e.Code, &status) != nil {
			_ = json.Unmarshal(e.Code, &code)
		}
		return "", errorReason(status, e.Message, code)
	}
	if len(parsed.Choices) == 0 {
		return "", ""
	}
	message := parsed.Choices[0].Message
	var text string
	if json.Unmarshal(message["content"], &text) != nil {
		return contentText(message["content"]), ""
	}
	_, hasReasoning := message["reasoning"]
	_, hasReasoningContent := message["reasoning_content"]
	if loc := thinkingBlock.FindStringIndex(text); loc != nil && !hasReasoning && !hasReasoningContent {
		text = text[loc[1]:]
	}
	return text, ""
}

// verdictFor reads one verdict; flagged must be a boolean and a present explanation must be a string.
func verdictFor(raw json.RawMessage) verdict {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	var flagged bool
	explanation, hasExplanation := fields["explanation"]
	var text string
	if !present(fields["flagged"]) || json.Unmarshal(fields["flagged"], &flagged) != nil ||
		(hasExplanation && (!present(explanation) || json.Unmarshal(explanation, &text) != nil)) {
		return unavailable("error")
	}
	if !flagged {
		return verdict{Type: "evaluated", Outcome: "not_flagged"}
	}
	return verdict{Type: "evaluated", Outcome: "flagged", Explanation: &text}
}

// failureReason maps a failed reviewer call to its reason, or "" when CPA cannot route the reviewer model.
func failureReason(err error) string {
	status := 0
	if hostErr := (*pluginabi.Error)(nil); errors.As(err, &hostErr) {
		status = hostErr.HTTPStatus
	}
	body := err.Error()
	var parsed struct {
		Error *providerError `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &parsed)
	code := ""
	if parsed.Error != nil {
		_ = json.Unmarshal(parsed.Error.Code, &code)
		if status == 400 && code == "model_not_found" && strings.HasPrefix(parsed.Error.Message, "unknown provider for model ") {
			return ""
		}
	}
	return errorReason(status, body, code)
}

// errorReason reads a provider error's status and text; the first match wins.
func errorReason(status int, text, code string) string {
	lower := strings.ToLower(text)
	switch {
	case code == "cyber_policy" || code == "content_policy_violation":
		return "refused"
	case containsAny(text, "Request Timeout Error", "Request timed out", "Timed out generating response", "The read operation timed out"):
		return "timeout"
	case (status == 429 && bare429.MatchString(text)) || rateLimit.MatchString(lower) || strings.Contains(lower, "service tier capacity exceeded"):
		return "error"
	case contextWindowExceeded(lower):
		return "input_too_long"
	case strings.Contains(text, "A timeout occurred"):
		return "timeout"
	case strings.Contains(text, "invalid_request_error") && strings.Contains(text, "content_policy_violation"),
		strings.Contains(text, "Invalid prompt") && strings.Contains(text, "violating our usage policy"),
		strings.Contains(lower, "request was rejected as a result of the safety system"):
		return "refused"
	case status == 408 || status == 504:
		return "timeout"
	}
	return "error"
}

func contextWindowExceeded(lower string) bool {
	if strings.Contains(lower, "string_above_max_length") {
		return false
	}
	return containsAny(lower, "exceed context limit", "this model's maximum context length is",
		"requested token count exceeds the model's maximum context length", "string too long. expected a string with maximum length",
		"model's maximum context limit", "is longer than the model's context length", "input tokens exceed the configured limit",
		"`inputs` tokens + `max_new_tokens` must be", "exceeds the available context size", "exceeds the maximum number of tokens allowed",
		`"code": "context_length_exceeded"`, "prompt is too long") ||
		(strings.Contains(lower, "current length is") && strings.Contains(lower, "while limit is")) ||
		(strings.Contains(lower, "maximum input length is") && strings.Contains(lower, "tokens")) ||
		(strings.Contains(lower, "input too long:") && strings.Contains(lower, "input tokens, limit is"))
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func unavailable(reason string) verdict {
	return verdict{Type: "unavailable", Reason: reason}
}
