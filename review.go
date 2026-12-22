package main

import (
	"cmp"
	"context"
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
	// reviewerMaxAttempts bounds re-asks from unvalidated reviewer_max_retries.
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
// Only a completed error can move to a backup. CPA cannot cancel a single host.model.execute,
// so a local timeout ends the entire review rather than leaving two reviewers running.
func (r *review) verdicts(uses []*toolUse, callbackID string) (map[string]verdict, bool) {
	deadline := time.Now().Add(r.cfg.ReviewerTimeout)
	models := r.cfg.reviewers()
	current := 0
	retries := defaultReviewerMaxRetries
	if r.cfg.ReviewerMaxRetries != nil {
		retries = *r.cfg.ReviewerMaxRetries
	}
	retries = min(max(retries, 0), reviewerMaxAttempts-1)
	out := map[string]verdict{}
	pending := uses
	var firstReply, lastReply []byte
	var lastErr error
	var routed, consumed, rescued bool
	var reason, prevText string
	for len(pending) > 0 {
		model := models[current]
		body := r.requestBody(model, pending, prevText)
		o := r.waitForReviewer(model, body, callbackID, deadline)
		if errors.Is(o.err, errTimeout) {
			reason, lastErr = "timeout", o.err
			break
		}
		var text, failure string
		if o.err != nil {
			failure = failureReason(o.err)
		} else {
			if !consumed {
				firstReply = o.body
			}
			consumed = true
			lastReply = o.body
			text, failure = replyText(o.body)
			if failure == "canceled" {
				reason = "error"
				break
			}
		}
		if o.err != nil || failure != "" {
			routed = routed || consumed || failure != ""
			if !routed && current+1 == len(models) {
				logWarning(callbackID, "auto mode reviewer is not served by this proxy", model, o.err, nil)
				return nil, false
			}
			if failure == "refused" || current+1 == len(models) || reviewCanceled(o.err) {
				reason, lastErr = cmp.Or(failure, "error"), o.err
				break
			}
			logWarning(callbackID, "auto mode reviewer failed, trying "+models[current+1]+": "+cmp.Or(failure, "not served by this proxy"), model, o.err, o.body)
			current++
			continue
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
		pending = next
		if len(pending) == 0 {
			break
		}
		if retries == 0 {
			reason = "error"
			break
		}
		retries--
		rescued, prevText = true, text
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
	body []byte
	err  error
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

// An HTTP 499 is how a client abort can reach us across the host RPC boundary.
func reviewCanceled(err error) bool {
	var e *pluginabi.Error
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &e) && e.HTTPStatus == 499)
}

// The outer request context is owned by CPA. Check it before every dispatch,
// including retries after a host error, which can lose its cancellation type over RPC.
func (r *review) waitForReviewer(model string, body []byte, callbackID string, deadline time.Time) reviewOutcome {
	left := time.Until(deadline)
	if left <= 0 {
		return reviewOutcome{err: errTimeout}
	}
	timer := time.NewTimer(left)
	defer timer.Stop()
	host := callHost
	done := make(chan reviewOutcome, 1)
	go func() {
		if callbackID != "" {
			raw, err := host(pluginabi.MethodHostContextDone, pluginapi.HostContextDoneRequest{HostCallbackID: callbackID})
			var state pluginapi.HostContextDoneResponse
			if err != nil || json.Unmarshal(raw, &state) != nil || state.Done {
				done <- reviewOutcome{err: context.Canceled}
				return
			}
		}
		if !time.Now().Before(deadline) {
			done <- reviewOutcome{err: errTimeout}
			return
		}
		done <- r.callOnce(host, model, body, callbackID)
	}()
	select {
	case result := <-done:
		if time.Now().Before(deadline) {
			return result
		}
	case <-timer.C:
	}
	return reviewOutcome{err: errTimeout}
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
		if resp.StatusCode == 499 {
			errCall = context.Canceled
		}
	}
	return reviewOutcome{body: resp.Body, err: errCall}
}

// replyText is the first choice's content without a leading thinking block, or the reason for an error the
// provider put in a successful response.
func replyText(reply []byte) (string, string) {
	var parsed struct {
		Choices []struct {
			Message      map[string]json.RawMessage `json:"message"`
			FinishReason string                     `json:"finish_reason"`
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
		if status == 499 || code == "499" {
			return "", "canceled"
		}
		return "", errorReason(status, e.Message, code)
	}
	if len(parsed.Choices) == 0 {
		return "", ""
	}
	message := parsed.Choices[0].Message
	if parsed.Choices[0].FinishReason == "content_filter" || (present(message["refusal"]) && string(message["refusal"]) != `""`) {
		return "", "refused"
	}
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
