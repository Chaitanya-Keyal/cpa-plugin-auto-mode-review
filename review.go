package main

import (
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

const reviewerMaxTokens = 4096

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

// results returns the safeguard_results array; truncated calls are never reviewed.
func (r *review) results(uses []*toolUse, callbackID string) string {
	var complete []*toolUse
	for _, use := range uses {
		if !use.truncated {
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
		}
	}
	return encode([]any{map[string]any{"type": "dangerous_tool_use", "status": map[string]any{"type": "available", "tool_uses": toolUses}}})
}

// verdicts asks the reviewer about the complete calls; served is false when CPA cannot route the reviewer model.
func (r *review) verdicts(uses []*toolUse, callbackID string) (map[string]verdict, bool) {
	deadline := time.Now().Add(r.cfg.ReviewerTimeout)
	maxRetries := defaultReviewerMaxRetries
	if r.cfg.ReviewerMaxRetries != nil {
		maxRetries = *r.cfg.ReviewerMaxRetries
	}
	out := map[string]verdict{}
	pending := uses
	prevText := ""
	var reply, origReply []byte
	var errCall error
	callReason := ""
	rescued := false
	for attempt := 0; ; attempt++ {
		reply, errCall = r.call(pending, callbackID, deadline, prevText)
		if attempt == 0 {
			origReply = reply
		}
		callReason = ""
		if errCall != nil {
			if callReason = failureReason(errCall); callReason == "" {
				if attempt == 0 {
					logWarning(callbackID, "auto mode reviewer is not served by this proxy", r.cfg.ClassifierModel, errCall, nil)
					return nil, false
				}
				// A retry that cannot route the model keeps the verdicts already evaluated instead of answering unsupported.
				break
			}
		}
		text := ""
		if callReason == "" {
			text, callReason = replyText(reply)
		}
		verdicts, repaired := parseVerdicts(text)
		rescued = rescued || repaired
		var next []*toolUse
		for _, use := range pending {
			if callReason != "" {
				out[use.ID] = unavailable(callReason)
			} else {
				out[use.ID] = verdictFor(verdicts[use.ID])
			}
			if out[use.ID].Type != "evaluated" {
				next = append(next, use)
			}
		}
		// Retry only when the call succeeded but left calls without a usable verdict.
		if len(next) == 0 || callReason != "" || attempt >= maxRetries || !time.Now().Before(deadline) {
			break
		}
		pending = next
		rescued = true
		prevText = text
	}
	evaluated := 0
	for _, use := range uses {
		if out[use.ID].Type == "evaluated" {
			evaluated++
		}
	}
	switch {
	case evaluated == 0:
		reason := callReason
		if reason == "" {
			reason = "error"
		}
		logWarning(callbackID, "auto mode reviewer gave no verdicts: "+reason, r.cfg.ClassifierModel, errCall, reply)
	case evaluated < len(uses):
		logWarning(callbackID, "auto mode reviewer gave unusable verdicts: "+encode(out), r.cfg.ClassifierModel, nil, origReply)
	case rescued:
		logWarning(callbackID, "auto mode reviewer reply needed repair or retry", r.cfg.ClassifierModel, nil, origReply)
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

func (r *review) call(uses []*toolUse, callbackID string, deadline time.Time, prevText string) ([]byte, error) {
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
	body := encode(map[string]any{
		"model":      r.cfg.ClassifierModel,
		"messages":   []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": user}},
		"max_tokens": reviewerMaxTokens,
	})
	type outcome struct {
		body []byte
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		raw, errCall := callHost(pluginabi.MethodHostModelExecute, struct {
			pluginapi.HostModelExecutionRequest
			HostCallbackID string `json:"host_callback_id,omitempty"`
		}{pluginapi.HostModelExecutionRequest{EntryProtocol: "openai", ExitProtocol: "openai", Model: r.cfg.ClassifierModel, Body: []byte(body)}, callbackID})
		var resp pluginapi.HostModelExecutionResponse
		if errCall == nil {
			errCall = json.Unmarshal(raw, &resp)
		}
		done <- outcome{resp.Body, errCall}
	}()
	// host.model has no cancel, so a call past the limit is left to finish on its own.
	select {
	case o := <-done:
		return o.body, o.err
	case <-time.After(time.Until(deadline)):
		return nil, errTimeout
	}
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
		_ = json.Unmarshal(e.Code, &status)
		return "", errorReason(status, e.Message, "")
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
	if errors.Is(err, errTimeout) {
		return "timeout"
	}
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
	case containsAny(text, "Request Timeout Error", "Request timed out", "Timed out generating response", "The read operation timed out"):
		return "timeout"
	case code == "cyber_policy":
		return "refused"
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
