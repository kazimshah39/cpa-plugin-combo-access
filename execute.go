package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type execution struct {
	pluginapi.ExecutorRequest
	HostCallbackID string `json:"host_callback_id"`
	StreamID       string `json:"stream_id"`
}
type hostRequest struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id"`
}
type streamOutput struct {
	ID      string    `json:"stream_id"`
	Payload []byte    `json:"payload,omitempty"`
	Error   string    `json:"error,omitempty"`
	Detail  *rpcError `json:"error_detail,omitempty"`
}

func (a *application) execute(raw []byte, stream bool) (any, error) {
	var req execution
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	model := metaString(req.Metadata, requestedModelKey)
	if model == "" {
		model = strings.TrimSpace(req.Model)
	}
	scope := caller(req.Metadata)
	s := a.state.Load()
	if s == nil || !s.allows(scope, model) {
		return nil, rpcFailure(403, "model_access_denied", "This API key cannot call this combo.")
	}
	c, found := s.byName[strings.ToLower(model)]
	if !found || !c.Enabled {
		return nil, rpcFailure(403, "model_access_denied", "This API key cannot call this combo.")
	}
	plan := s.plans[c.ID]
	if len(plan) == 0 {
		return nil, rpcFailure(503, "empty_combo", "This combo has no available models. Enable a child combo or add a model.")
	}
	if (req.SourceFormat != openAI && req.SourceFormat != responses) || req.HostCallbackID == "" {
		return nil, rpcFailure(400, "unsupported", "Combo Access supports OpenAI Chat Completions and Responses requests.")
	}
	payload := req.Payload
	if len(payload) == 0 {
		payload = req.OriginalRequest
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return nil, rpcFailure(400, "invalid_request", "Expected a JSON model request.")
	}
	build := func(target candidate) hostRequest {
		body["model"], _ = json.Marshal(target.Model)
		data, _ := json.Marshal(body)
		// The authenticated scope is carried by CPA. Do not forward downstream client authorization.
		headers := req.Headers.Clone()
		headers.Del("Authorization")
		headers.Del("X-Api-Key")
		headers.Del("X-Goog-Api-Key")
		headers.Del("Cookie")
		query := req.Query
		if len(query) > 0 {
			query = make(map[string][]string, len(req.Query))
			for k, v := range req.Query {
				if k != "key" && k != "auth_token" && k != "api_key" {
					query[k] = v
				}
			}
		}
		return hostRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{EntryProtocol: req.SourceFormat, ExitProtocol: req.SourceFormat, Model: target.Model, ForcedProvider: target.Provider, Body: data, Stream: stream, Headers: headers, Query: query, CallerScope: scope}, HostCallbackID: req.HostCallbackID}
	}
	if !stream {
		var response pluginapi.HostModelExecutionResponse
		err := tryCandidates(c.Name, plan, func(target candidate, _ func([]byte) error) error {
			response = pluginapi.HostModelExecutionResponse{}
			if err := a.call(pluginabi.MethodHostModelExecute, build(target), &response); err != nil {
				return err
			}
			if response.StatusCode < 200 || response.StatusCode >= 300 {
				return statusFailure(response.StatusCode)
			}
			if len(response.Body) == 0 {
				return statusFailure(502)
			}
			return nil
		}, nil)
		if err != nil {
			return nil, err
		}
		return pluginapi.ExecutorResponse{Payload: response.Body, Headers: response.Headers}, nil
	}
	if req.StreamID == "" {
		return nil, rpcFailure(500, "stream_unavailable", "CPA did not create a combo output stream.")
	}
	a.streamMu.Lock()
	if a.draining {
		a.streamMu.Unlock()
		return nil, statusFailure(503)
	}
	a.streams.Add(1)
	a.streamMu.Unlock()
	go func() {
		defer a.streams.Done()
		err := tryCandidates(c.Name, plan, func(target candidate, emit func([]byte) error) error { return a.streamCandidate(build(target), emit) }, func(payload []byte) error {
			return a.call(pluginabi.MethodHostStreamEmit, streamOutput{ID: req.StreamID, Payload: payload}, nil)
		})
		close := streamOutput{ID: req.StreamID}
		if err != nil {
			close.Error = err.Error()
			_ = errors.As(err, &close.Detail)
		}
		_ = a.call(pluginabi.MethodHostStreamClose, close, nil)
	}()
	return map[string]any{"headers": http.Header{"Content-Type": {"text/event-stream"}}}, nil
}

func (a *application) streamCandidate(req hostRequest, emit func([]byte) error) error {
	var started pluginapi.HostModelStreamResponse
	if err := a.call(pluginabi.MethodHostModelExecuteStream, req, &started); err != nil {
		return err
	}
	if started.StreamID != "" {
		defer a.call(pluginabi.MethodHostModelStreamClose, pluginapi.HostModelStreamCloseRequest{StreamID: started.StreamID}, nil)
	}
	if started.StatusCode < 200 || started.StatusCode >= 300 {
		return statusFailure(started.StatusCode)
	}
	if started.StreamID == "" {
		return statusFailure(502)
	}
	for {
		var chunk pluginapi.HostModelStreamReadResponse
		if err := a.call(pluginabi.MethodHostModelStreamRead, pluginapi.HostModelStreamReadRequest{StreamID: started.StreamID}, &chunk); err != nil {
			return err
		}
		if len(chunk.Payload) > 0 {
			if err := emit(chunk.Payload); err != nil {
				return err
			}
		}
		if chunk.Error != "" {
			return rpcFailure(502, "upstream_stream_failed", "The upstream stream ended with an error.")
		}
		if chunk.Done {
			return nil
		}
	}
}

func tryCandidates(name string, plan []candidate, run func(candidate, func([]byte) error) error, emit func([]byte) error) error {
	var err error
	committed := false
	var send func([]byte) error
	if emit != nil {
		send = func(data []byte) error {
			if len(data) == 0 {
				return nil
			}
			committed = true
			return emit(data)
		}
	}
	for index, target := range plan {
		err = run(target, send)
		if err == nil && emit != nil && !committed {
			err = statusFailure(502)
		}
		if err == nil {
			return nil
		}
		status := statusCode(err)
		if committed {
			return rpcFailure(status, "combo_stream_failed", "The combo stream ended after output started; no other model was tried.")
		}
		if !retryable(status) || index == len(plan)-1 {
			return rpcFailure(status, "combo_failed", fmt.Sprintf("Combo %q did not complete (attempt %d of %d, HTTP %d).", name, index+1, len(plan), status))
		}
	}
	return rpcFailure(503, "empty_combo", "This combo has no available models.")
}

func retryable(status int) bool {
	switch status {
	case 429, 500, 502, 503, 504:
		return true
	}
	return false
}
func statusCode(err error) int {
	var detail *rpcError
	if errors.As(err, &detail) && detail.HTTPStatus >= 400 && detail.HTTPStatus <= 599 {
		return detail.HTTPStatus
	}
	return 500
}
func statusFailure(status int) error {
	if status < 400 || status > 599 {
		status = 502
	}
	return rpcFailure(status, "upstream_failure", http.StatusText(status))
}
