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
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	pluginName                      = "auto-mode-review"
	defaultTranscriptCharBudget     = 24000
	defaultTranscriptEntryCharLimit = 2000
	defaultToolResultCharLimit      = 500
	defaultReviewerTimeout          = 90 * time.Second
	defaultReviewerMaxRetries       = 2
)

var (
	currentConfig atomic.Pointer[pluginConfig]
	streams       sync.Map // RequestID -> *streamState
)

type pluginConfig struct {
	ClassifierModel          string        `yaml:"classifier_model"`
	ClassifierFallbackModels []string      `yaml:"classifier_fallback_models"`
	ClassifierPrompt         string        `yaml:"classifier_prompt"`
	TranscriptCharBudget     int           `yaml:"transcript_char_budget"`
	TranscriptEntryCharLimit int           `yaml:"transcript_entry_char_limit"`
	ToolResultCharLimit      int           `yaml:"tool_result_char_limit"`
	ReviewerTimeout          time.Duration `yaml:"reviewer_timeout"`
	ReviewerMaxRetries       *int          `yaml:"reviewer_max_retries"`
	UnreviewedTools          *[]string     `yaml:"unreviewed_tools"`

	unreviewed map[string]bool
}

// defaultUnreviewedTools are the tools whose verdict Claude Code does not use: it runs a call to one
// of them even when the review flags it (checked against Claude Code 2.1.351). They only read,
// look up or report, so reviewing them costs a reviewer call that changes nothing.
var defaultUnreviewedTools = []string{"Read", "ToolSearch", "ListAgents", "ReportFindings"}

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

type toolUse struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	truncated bool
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
	cfg.ClassifierModel = strings.TrimSpace(cfg.ClassifierModel)
	cfg.ClassifierFallbackModels = fallbackModels(cfg.ClassifierModel, cfg.ClassifierFallbackModels)
	unreviewed := defaultUnreviewedTools
	if cfg.UnreviewedTools != nil {
		unreviewed = *cfg.UnreviewedTools
	}
	cfg.unreviewed = map[string]bool{}
	for _, name := range unreviewed {
		if name = strings.TrimSpace(name); name != "" {
			cfg.unreviewed[name] = true
		}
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

// fallbackModels trims the backup reviewers and drops blanks, repeats and the primary reviewer.
func fallbackModels(primary string, models []string) []string {
	seen := map[string]bool{primary: true}
	var out []string
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model != "" && !seen[model] {
			seen[model] = true
			out = append(out, model)
		}
	}
	return out
}

// reviewers lists the reviewer models in the order they are tried.
func (c *pluginConfig) reviewers() []string {
	return append([]string{c.ClassifierModel}, c.ClassifierFallbackModels...)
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
			Version:          "0.2.4-fork.dev",
			Author:           "Logan Russell",
			GitHubRepository: "https://github.com/Chaitanya-Keyal/cpa-plugin-auto-mode-review",
			ConfigFields: []pluginapi.ConfigField{
				{Name: "classifier_model", Type: pluginapi.ConfigFieldTypeString, Description: "Model that reviews Claude Code auto mode tool calls. Empty turns reviews off."},
				{Name: "classifier_fallback_models", Type: pluginapi.ConfigFieldTypeArray, Default: []string{}, Description: "Models tried in order after a reviewer returns an error. A refusal stops the review."},
				{Name: "unreviewed_tools", Type: pluginapi.ConfigFieldTypeArray, Default: defaultUnreviewedTools, Description: "Tools never sent to the reviewer; their calls are answered unavailable. An empty list reviews every tool."},
				{Name: "classifier_prompt", Type: pluginapi.ConfigFieldTypeString, Description: "Replaces the reviewer's policy; the reply format is always appended."},
				{Name: "transcript_char_budget", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultTranscriptCharBudget, Description: "Characters of conversation the reviewer reads."},
				{Name: "transcript_entry_char_limit", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultTranscriptEntryCharLimit, Description: "Characters kept from each message, earlier tool call and compaction summary."},
				{Name: "tool_result_char_limit", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultToolResultCharLimit, Description: "Characters kept from each tool result."},
				{Name: "reviewer_timeout", Type: pluginapi.ConfigFieldTypeString, Default: defaultReviewerTimeout.String(), Description: "Wall-clock budget for one review, including retries."},
				{Name: "reviewer_max_retries", Type: pluginapi.ConfigFieldTypeInteger, Default: defaultReviewerMaxRetries, Description: "Re-asks for missing verdicts. 0 disables re-asks."},
			},
		},
	}
	r.Metadata.Version = forkVersion(r.Metadata.Version)
	r.Capabilities.ResponseInterceptor = true
	r.Capabilities.StreamChunkInterceptor = true
	r.Capabilities.RequestLifecyclePlugin = true
	return r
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
	}
	if err == nil || reply != nil {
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
