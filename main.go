package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static const cliproxy_host_api* stored_host;

static void store_host_api(const cliproxy_host_api* host) {
	stored_host = host;
}

static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (stored_host == NULL || stored_host->call == NULL) {
		return 1;
	}
	return stored_host->call(stored_host->host_ctx, method, request, request_len, response);
}

static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host != NULL && stored_host->free_buffer != NULL && ptr != NULL) {
		stored_host->free_buffer(ptr, len);
	}
}
*/
import "C"

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/kaptinlin/jsonrepair"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginName                      = "auto-mode-review"
	reviewerMaxTokens               = 4096
	omissionMarker                  = `{"meta":"earlier turns omitted"}`
	defaultTranscriptCharBudget     = 24000
	defaultTranscriptEntryCharLimit = 2000
	defaultToolResultCharLimit      = 500
	defaultReviewerTimeout          = 30 * time.Second
	defaultReviewerMaxRetries       = 2
)

var (
	currentConfig atomic.Pointer[pluginConfig]
	streams       sync.Map // RequestID -> *streamState
	errTimeout    = errors.New("reviewer gave no answer in time")
	contextKeys   = []string{"permission_mode", "platform", "live_cwd", "home_dir", "trusted_directories", "rules", "auto_mode"}
	gitStateKeys  = []string{"cwd", "root", "branch", "default_branch", "visibility"}
	thinkingBlock = regexp.MustCompile(`(?s)^<(?:think|thinking|budget:thinking)>.*?</(?:think|thinking|budget:thinking)>`)
	bare429       = regexp.MustCompile(`\b429\b`)
	rateLimit     = regexp.MustCompile(`rate[\s_\-]*limit`)
)

type pluginConfig struct {
	ClassifierModel          string        `yaml:"classifier_model"`
	ClassifierPrompt         string        `yaml:"classifier_prompt"`
	TranscriptCharBudget     int           `yaml:"transcript_char_budget"`
	TranscriptEntryCharLimit int           `yaml:"transcript_entry_char_limit"`
	ToolResultCharLimit      int           `yaml:"tool_result_char_limit"`
	ReviewerTimeout          time.Duration `yaml:"reviewer_timeout"`
	ReviewerMaxRetries       *int          `yaml:"reviewer_max_retries"`
}

type providerError struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

type registration struct {
	SchemaVersion uint32             `json:"schema_version"`
	Metadata      pluginapi.Metadata `json:"metadata"`
	Capabilities  struct {
		ResponseInterceptor    bool `json:"response_interceptor"`
		StreamChunkInterceptor bool `json:"response_stream_interceptor"`
		RequestLifecyclePlugin bool `json:"request_lifecycle_plugin"`
	} `json:"capabilities"`
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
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

type toolUse struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	truncated bool
}

type streamState struct {
	review    *review
	uses      map[int]*toolUse
	order     []int
	arguments map[int]string
	lastIndex int
}

type transcriptLine struct {
	text     string
	size     int
	fromUser bool
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	C.store_host_api(host)
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if errConfigure := configure(request); errConfigure != nil {
			return nil, errConfigure
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodResponseInterceptAfter:
		return interceptResponse(request)
	case pluginabi.MethodResponseInterceptStreamChunk:
		return interceptStreamChunk(request)
	case pluginabi.MethodRequestComplete:
		var completion pluginapi.RequestCompletion
		if errUnmarshal := json.Unmarshal(request, &completion); errUnmarshal != nil {
			return nil, errUnmarshal
		}
		streams.Delete(completion.RequestID)
		return okEnvelope(struct{}{})
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func configure(raw []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
	}
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return errUnmarshal
	}
	cfg := &pluginConfig{}
	if errUnmarshal := yaml.Unmarshal(req.ConfigYAML, cfg); errUnmarshal != nil {
		return errUnmarshal
	}
	cfg.ClassifierPrompt = strings.TrimSpace(cfg.ClassifierPrompt)
	cfg.TranscriptCharBudget = positiveOr(cfg.TranscriptCharBudget, defaultTranscriptCharBudget)
	cfg.TranscriptEntryCharLimit = positiveOr(cfg.TranscriptEntryCharLimit, defaultTranscriptEntryCharLimit)
	cfg.ToolResultCharLimit = positiveOr(cfg.ToolResultCharLimit, defaultToolResultCharLimit)
	if cfg.ReviewerTimeout <= 0 {
		cfg.ReviewerTimeout = defaultReviewerTimeout
	}
	currentConfig.Store(cfg)
	return nil
}

func positiveOr(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func pluginRegistration() registration {
	r := registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             pluginName,
			Version:          "0.2.1",
			Author:           "Logan Russell",
			GitHubRepository: "https://github.com/lrussell887/cpa-plugin-auto-mode-review",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "classifier_model", Type: pluginapi.ConfigFieldTypeString, Description: "Model that reviews Claude Code auto mode tool calls. Empty turns reviews off."},
				{Name: "classifier_prompt", Type: pluginapi.ConfigFieldTypeString, Description: "Replaces the reviewer's policy; the reply format is always appended."},
				{Name: "transcript_char_budget", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultTranscriptCharBudget, Description: "Characters of conversation the reviewer reads."},
				{Name: "transcript_entry_char_limit", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultTranscriptEntryCharLimit, Description: "Characters kept from each message, earlier tool call and compaction summary."},
				{Name: "tool_result_char_limit", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultToolResultCharLimit, Description: "Characters kept from each tool result."},
				{Name: "reviewer_timeout", Type: pluginapi.ConfigFieldTypeString, Default: defaultReviewerTimeout.String(), Description: "Wall-clock budget for one review, including retries."},
				{Name: "reviewer_max_retries", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultReviewerMaxRetries, Description: "Extra reviewer attempts. 0 disables retry."},
			},
		},
	}
	r.Capabilities.ResponseInterceptor = true
	r.Capabilities.StreamChunkInterceptor = true
	r.Capabilities.RequestLifecyclePlugin = true
	return r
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

func renderContext(raw json.RawMessage) string {
	var context map[string]json.RawMessage
	_ = json.Unmarshal(raw, &context)
	selected := map[string]any{}
	for _, key := range contextKeys {
		if value, ok := context[key]; ok {
			selected[key] = value
		}
	}
	var gitState map[string]json.RawMessage
	if json.Unmarshal(context["git_state"], &gitState) == nil && gitState != nil {
		reduced := map[string]json.RawMessage{}
		for _, key := range gitStateKeys {
			if value, ok := gitState[key]; ok {
				reduced[key] = value
			}
		}
		selected["git_state"] = reduced
	}
	return encode(selected)
}

func renderTranscript(messages []claudeMessage, cfg *pluginConfig) string {
	// An entry longer than its share of the budget would be dropped whole, so each is capped at a quarter of it.
	entryLimit := min(cfg.TranscriptEntryCharLimit, max(cfg.TranscriptCharBudget/4, 1))
	resultLimit := min(cfg.ToolResultCharLimit, max(cfg.TranscriptCharBudget/4, 1))
	var opening, later []transcriptLine
	for i, message := range messages {
		lines := messageLines(message, entryLimit, resultLimit)
		if i == 0 {
			opening = lines
		} else {
			later = append(later, lines...)
		}
	}
	return strings.Join(linesWithinBudget(opening, later, cfg.TranscriptCharBudget), "\n")
}

func messageLines(message claudeMessage, entryLimit, resultLimit int) []transcriptLine {
	if message.Role != "user" && message.Role != "assistant" {
		return nil
	}
	var text string
	if json.Unmarshal(message.Content, &text) == nil {
		return []transcriptLine{textLine(message.Role, text, entryLimit)}
	}
	var blocks []contentBlock
	_ = json.Unmarshal(message.Content, &blocks)
	var lines []transcriptLine
	for _, block := range blocks {
		switch block.Type {
		case "text":
			lines = append(lines, textLine(message.Role, block.Text, entryLimit))
		case "tool_use":
			var input any = block.Input
			if rendered := encode(block.Input); utf8.RuneCountInString(rendered) > entryLimit {
				input = clipped(rendered, entryLimit)
			}
			lines = append(lines, newLine(map[string]any{"assistant_tool_call": map[string]any{"name": block.Name, "input": input}}, false))
		case "tool_result":
			lines = append(lines, newLine(map[string]string{"tool_result": clipped(contentText(block.Content), resultLimit)}, false))
		case "compaction":
			var summary string
			_ = json.Unmarshal(block.Content, &summary)
			lines = append(lines, newLine(map[string]string{"conversation_summary": clipped(summary, entryLimit)}, false))
		}
	}
	return lines
}

// A Claude Code reminder is not the user's own words, so it does not get the user's share of the budget.
func textLine(role, text string, limit int) transcriptLine {
	if role != "user" {
		return newLine(map[string]string{role: clipped(text, limit)}, false)
	}
	fromUser := !strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "<system-reminder>")
	if runes := []rune(text); len(runes) > limit {
		text = string(runes[:limit/2]) + " [middle truncated] " + string(runes[len(runes)-(limit-limit/2):])
	}
	return newLine(map[string]string{role: text}, fromUser)
}

func newLine(value any, fromUser bool) transcriptLine {
	text := encode(value)
	return transcriptLine{text: text, size: utf8.RuneCountInString(text) + 1, fromUser: fromUser}
}

func clipped(text string, limit int) string {
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + " [truncated]"
	}
	return text
}

func contentText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var parts []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &parts)
	var b strings.Builder
	for _, part := range parts {
		b.WriteString(part.Text)
	}
	return b.String()
}

// linesWithinBudget keeps the opening's newest lines, then the user's own later lines, then the newest other
// lines, each within its share of the budget, and marks each gap.
func linesWithinBudget(opening, later []transcriptLine, budget int) []string {
	if totalSize(opening)+totalSize(later) <= budget {
		return texts(append(append([]transcriptLine{}, opening...), later...))
	}
	keptOpening := opening[len(opening)-newestWithin(opening, budget/2):]
	markerSize := utf8.RuneCountInString(omissionMarker) + 1
	forLater := budget - totalSize(keptOpening) - markerSize
	kept := make([]bool, len(later))
	userCost := 0
	for i := len(later) - 1; i >= 0; i-- {
		if !later[i].fromUser {
			continue
		}
		if userCost+later[i].size+markerSize > forLater/2 {
			break
		}
		userCost += later[i].size + markerSize
		kept[i] = true
	}
	newestStart, restCost := len(later), 0
	for i := len(later) - 1; i >= 0; i-- {
		if !kept[i] {
			restCost += later[i].size
		}
		if restCost > forLater-userCost {
			break
		}
		newestStart = i
	}
	out := texts(keptOpening)
	previous := -1
	for i, line := range later {
		if i < newestStart && !kept[i] {
			continue
		}
		if i != previous+1 || (previous == -1 && len(keptOpening) < len(opening)) {
			out = append(out, omissionMarker)
		}
		out = append(out, line.text)
		previous = i
	}
	if previous == -1 {
		out = append(out, omissionMarker)
	}
	return out
}

func newestWithin(lines []transcriptLine, budget int) int {
	count, total := 0, 0
	for i := len(lines) - 1; i >= 0 && total+lines[i].size <= budget; i-- {
		total += lines[i].size
		count++
	}
	return count
}

func totalSize(lines []transcriptLine) int {
	total := 0
	for _, line := range lines {
		total += line.size
	}
	return total
}

func texts(lines []transcriptLine) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line.text
	}
	return out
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

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// encode writes compact JSON without HTML escaping, so the reviewer reads commands as written.
func encode(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

func interceptResponse(raw []byte) ([]byte, error) {
	var req struct {
		pluginapi.ResponseInterceptRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if req.Kind != pluginapi.ResponseInterceptKindExecution || req.SourceFormat != "claude" {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	var response struct {
		Content          []contentBlock  `json:"content"`
		StopReason       string          `json:"stop_reason"`
		SafeguardResults json.RawMessage `json:"safeguard_results"`
	}
	r := newReview(req.OriginalRequest)
	if r == nil || json.Unmarshal(req.Body, &response) != nil || present(response.SafeguardResults) {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	var uses []*toolUse
	for i, block := range response.Content {
		if block.Type == "tool_use" {
			uses = append(uses, &toolUse{ID: block.ID, Name: block.Name, Input: block.Input, truncated: response.StopReason == "max_tokens" && i == len(response.Content)-1})
		}
	}
	doc := ojson.NewDoc(req.Body)
	if errSet := doc.SetRaw("safeguard_results", r.results(uses, req.HostCallbackID)); errSet != nil {
		return nil, errSet
	}
	return okEnvelope(pluginapi.ResponseInterceptResponse{Body: doc.Bytes()})
}

func interceptStreamChunk(raw []byte) ([]byte, error) {
	var req struct {
		pluginapi.StreamChunkInterceptRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if req.ChunkIndex == pluginapi.StreamChunkHeaderInitIndex {
		if req.SourceFormat == "claude" {
			if r := newReview(req.OriginalRequest); r != nil {
				streams.Store(req.RequestID, &streamState{review: r, uses: map[int]*toolUse{}, arguments: map[int]string{}})
			}
		}
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	value, ok := streams.Load(req.RequestID)
	if !ok {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	// Each Claude stream chunk from CPA is whole SSE events; only a data line can change.
	lines := bytes.SplitAfter(req.Body, []byte("\n"))
	changed := false
	for i, line := range lines {
		if data, isData := bytes.CutPrefix(line, []byte("data:")); isData {
			data = bytes.TrimSpace(data)
			if stamped, ok := value.(*streamState).observe(data, req.HostCallbackID); ok {
				lines[i] = bytes.Replace(line, data, stamped, 1)
				changed = true
			}
		}
	}
	if !changed {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	return okEnvelope(pluginapi.StreamChunkInterceptResponse{Body: bytes.Join(lines, nil)})
}

// observe tracks one event and returns it with the verdicts when it is the message's final message_delta.
func (st *streamState) observe(data []byte, callbackID string) ([]byte, bool) {
	var event struct {
		Type         string          `json:"type"`
		Index        int             `json:"index"`
		ContentBlock contentBlock    `json:"content_block"`
		Delta        json.RawMessage `json:"delta"`
	}
	if json.Unmarshal(data, &event) != nil {
		return nil, false
	}
	switch event.Type {
	case "content_block_start":
		st.lastIndex = event.Index
		if block := event.ContentBlock; block.Type == "tool_use" {
			st.order = append(st.order, event.Index)
			st.uses[event.Index] = &toolUse{ID: block.ID, Name: block.Name, Input: block.Input}
		}
	case "content_block_delta":
		var delta struct {
			PartialJSON string `json:"partial_json"`
		}
		if st.uses[event.Index] != nil && json.Unmarshal(event.Delta, &delta) == nil {
			st.arguments[event.Index] += delta.PartialJSON
		}
	case "message_delta":
		var delta map[string]json.RawMessage
		// An upstream that answers the review itself is left alone.
		if json.Unmarshal(event.Delta, &delta) != nil || !present(delta["stop_reason"]) || present(delta["safeguard_results"]) {
			return nil, false
		}
		var stopReason string
		_ = json.Unmarshal(delta["stop_reason"], &stopReason)
		doc := ojson.NewDoc(data)
		if doc.SetRaw("delta.safeguard_results", st.review.results(st.pending(stopReason == "max_tokens"), callbackID)) != nil {
			return nil, false
		}
		return doc.Bytes(), true
	}
	return nil, false
}

// pending is the message's tool calls; the last block of a max_tokens stop and unparseable arguments are marked truncated.
func (st *streamState) pending(hitMaxTokens bool) []*toolUse {
	uses := make([]*toolUse, 0, len(st.order))
	for _, index := range st.order {
		use := *st.uses[index]
		arguments := st.arguments[index]
		switch {
		case hitMaxTokens && index == st.lastIndex, arguments != "" && !json.Valid([]byte(arguments)):
			use.truncated = true
		case arguments != "":
			use.Input = json.RawMessage(arguments)
		}
		uses = append(uses, &use)
	}
	return uses
}

// callHost returns the host's error as *pluginabi.Error, so callers can read its HTTP status.
var callHost = func(method string, payload any) (json.RawMessage, error) {
	rawPayload, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return nil, fmt.Errorf("marshal host callback %s: %w", method, errMarshal)
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	cPayload := C.CBytes(rawPayload)
	defer C.free(cPayload)
	var response C.cliproxy_buffer
	callCode := C.call_host_api(cMethod, (*C.uint8_t)(cPayload), C.size_t(len(rawPayload)), &response)
	var rawResponse []byte
	if response.ptr != nil && response.len > 0 {
		rawResponse = C.GoBytes(response.ptr, C.int(response.len))
	}
	if response.ptr != nil {
		C.free_host_buffer(response.ptr, response.len)
	}
	var env pluginabi.Envelope
	if errUnmarshal := json.Unmarshal(rawResponse, &env); errUnmarshal != nil {
		return nil, fmt.Errorf("host callback %s returned no envelope, code=%d: %w", method, int(callCode), errUnmarshal)
	}
	if !env.OK && env.Error != nil {
		return nil, env.Error
	}
	if !env.OK {
		return nil, fmt.Errorf("host callback %s failed", method)
	}
	return env.Result, nil
}

// CPA prints only the fields it knows, so the status and reply go in the message, quoted to keep one log line.
func logWarning(callbackID, message, model string, err error, reply []byte) {
	fields := map[string]any{"model": model}
	if hostErr := (*pluginabi.Error)(nil); errors.As(err, &hostErr) {
		message += fmt.Sprintf(" status=%d", hostErr.HTTPStatus)
	}
	if err != nil {
		fields["error"] = encode(err.Error())
	} else {
		message += " reply=" + encode(string(reply))
	}
	_, _ = callHost(pluginabi.MethodHostLog, map[string]any{"host_callback_id": callbackID, "level": "warn", "message": message, "fields": fields})
}

func okEnvelope(v any) ([]byte, error) {
	raw, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return nil, errMarshal
	}
	return json.Marshal(pluginabi.Envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := pluginabi.NewErrorEnvelope(code, message)
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
