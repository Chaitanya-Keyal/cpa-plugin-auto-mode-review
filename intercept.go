package main

import (
	"bytes"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type streamState struct {
	review    *review
	uses      map[int]*toolUse
	order     []int
	arguments map[int]string
	lastIndex int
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
