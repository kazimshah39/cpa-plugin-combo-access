package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	comboStartupTimeout = 15 * time.Second
	maxStartupBytes     = 64 << 10
	maxStartupChunks    = 128
)

// CPA cannot cancel model.execute_stream until it returns a stream ID. Bound
// outstanding opens (including abandoned ones) separately from active streams.
var startupSlots = make(chan struct{}, 32)

func startupTimedOut() error {
	return rpcFailure(504, "combo_startup_timeout", "The model did not start producing output in time.")
}

func emptyStream() error {
	return rpcFailure(502, "empty_stream", "The upstream stream ended without output.")
}

// The SDK's close request does not yet expose the optional outcome. Keep the
// host stream ID and observation together; no caller or account identity is sent.
type candidateCloseRequest struct {
	StreamID string `json:"stream_id"`
	Outcome  string `json:"outcome,omitempty"`
}

func (a *application) closeCandidate(id, outcome string) {
	_ = a.call(pluginabi.MethodHostModelStreamClose, candidateCloseRequest{StreamID: id, Outcome: outcome}, nil)
}

func (a *application) openCandidate(ctx context.Context, req hostRequest) (pluginapi.HostModelStreamResponse, error) {
	type result struct {
		stream pluginapi.HostModelStreamResponse
		err    error
	}
	open := func() (r result) {
		r.err = a.call(pluginabi.MethodHostModelExecuteStream, req, &r.stream)
		return r
	}
	if ctx.Done() == nil {
		r := open()
		return r.stream, r.err
	}
	select {
	case startupSlots <- struct{}{}:
	default:
		return pluginapi.HostModelStreamResponse{}, rpcFailure(503, "combo_startup_busy", "Too many combo streams are opening.")
	}
	opened := make(chan result)
	// The parent stream is still counted in a.streams. Keep the ABI alive
	// until the worker has returned and cleaned up any late stream ID.
	a.streams.Add(1)
	go func() {
		defer a.streams.Done()
		defer func() { <-startupSlots }()
		r := open()
		select {
		case opened <- r:
		case <-ctx.Done():
			if r.stream.StreamID != "" {
				a.closeCandidate(r.stream.StreamID, "")
			}
		}
	}()
	select {
	case r := <-opened:
		return r.stream, r.err
	case <-ctx.Done():
		return pluginapi.HostModelStreamResponse{}, startupTimedOut()
	}
}

func (a *application) streamCandidate(ctx context.Context, req hostRequest, emit func([]byte) error, attempt *attemptObservation) (result error) {
	outcome := ""
	committed, forwarded := false, false
	send := func(payload []byte) error {
		err := emit(payload)
		if err == nil && len(payload) != 0 {
			forwarded = true
		}
		return err
	}
	attempt.stage = "open"
	openedAt := time.Now()
	started, err := a.openCandidate(ctx, req)
	stop := func() bool { return true }
	timedOut := func() bool { return ctx.Err() != nil }
	keepWaiting := func() {}
	if started.StreamID != "" {
		var once sync.Once
		close := func(reason string) { once.Do(func() { a.closeCandidate(started.StreamID, reason) }) }
		defer func() {
			if committed && result != nil {
				outcome = "interrupted"
			} else if result == nil && forwarded {
				outcome = "forwarded"
			}
			close(outcome)
		}()
		stop = context.AfterFunc(ctx, func() { close("") }) // Closing the host stream unblocks stream_read.
		defer func() { stop() }()
		// Hidden thinking proves the model is working. Replace the fixed startup
		// deadline with a silence limit that restarts on each thinking event.
		var idle *time.Timer
		var expired atomic.Bool
		keepWaiting = func() {
			if _, limited := ctx.Deadline(); !limited {
				return
			}
			if idle != nil {
				idle.Reset(comboStartupTimeout)
				return
			}
			if !stop() {
				return // The startup deadline already closed this stream.
			}
			idle = time.AfterFunc(comboStartupTimeout, func() {
				expired.Store(true)
				close("")
			})
			stop, timedOut = idle.Stop, expired.Load
		}
	}
	if ctx.Err() != nil {
		return startupTimedOut()
	}
	if err != nil {
		// CPA can wrap a structured upstream error in a generic startup failure.
		hostStatus := statusCode(err)
		if status := streamErrorStatus([]byte(err.Error())); status != 0 && hostStatus != http.StatusPaymentRequired && canTryNextCandidate(hostStatus) {
			return statusFailure(status)
		}
		return classifyHostQuotaError(err, attempt)
	}
	if started.StatusCode < 200 || started.StatusCode >= 300 {
		return classifyHostQuotaError(statusFailure(started.StatusCode), attempt)
	}
	if started.StreamID == "" {
		return rpcFailure(502, "stream_unavailable", "CPA did not open an upstream stream.")
	}
	attempt.stage = "await_output"
	opening := &streamOpening{protocol: req.ExitProtocol}
	for {
		var chunk pluginapi.HostModelStreamReadResponse
		err := a.call(pluginabi.MethodHostModelStreamRead, pluginapi.HostModelStreamReadRequest{StreamID: started.StreamID}, &chunk)
		if opening != nil && timedOut() {
			return startupTimedOut()
		}
		if err != nil {
			return err
		}
		if len(chunk.Payload) > 0 {
			if opening == nil {
				if err := send(chunk.Payload); err != nil {
					return err
				}
			} else {
				attempt.openingChunks = min(maxStartupChunks+1, attempt.openingChunks+1)
				attempt.openingBytes = min(maxStartupBytes+1, attempt.openingBytes+len(chunk.Payload))
				opening.thinking = false
				kind, err := opening.inspect(chunk.Payload)
				if err != nil {
					outcome = "failed_before_output"
					return err
				}
				if kind == streamEmptyEnd {
					outcome = "empty_stream"
					return emptyStream()
				}
				// A large opening is not evidence of failure. Release the original
				// stream if we cannot keep inspecting it within our bounds.
				// Once the normal window has passed, stop hiding a model that is
				// still thinking so clients and proxies see a live response.
				release := opening.thinking && time.Since(openedAt) >= comboStartupTimeout
				if kind != streamMetadata || release || !opening.hold(chunk.Payload) {
					if !stop() || timedOut() {
						return startupTimedOut()
					}
					switch kind {
					case streamOutputReady:
						attempt.firstOutput = time.Now()
						attempt.commitReason = "useful_output"
					case streamUnclassified:
						attempt.commitReason = "unclassified_output"
					default:
						attempt.commitReason = "inspection_limit"
						if release {
							attempt.commitReason = "thinking"
						}
					}
					attempt.stage = "forward"
					committed = true
					for _, saved := range opening.held {
						if err := send(saved); err != nil {
							return err
						}
					}
					if err := send(chunk.Payload); err != nil {
						return err
					}
					opening = nil
				} else if opening.thinking {
					keepWaiting()
				}
			}
		}
		if chunk.Error != "" {
			outcome = "failed_before_output"
			attempt.streamFailure = streamFailureKind(chunk.Error)
			return candidateStreamError(chunk.Error)
		}
		if chunk.Done {
			if opening != nil {
				if len(opening.pending) == 0 {
					outcome = "empty_stream"
					return emptyStream()
				}
				// An unfinished or unrecognized frame is not a known empty stream.
				if !stop() || timedOut() {
					return startupTimedOut()
				}
				attempt.stage, attempt.commitReason = "forward", "unclassified_end"
				committed = len(opening.held) > 0
				for _, saved := range opening.held {
					if err := send(saved); err != nil {
						return err
					}
				}
			}
			outcome = ""
			return nil
		}
	}
}

type streamOpening struct {
	protocol string
	held     [][]byte
	size     int
	// Responses may split one SSE event across host chunks. held preserves
	// the original chunk boundaries for replay; pending is only for inspection.
	pending []byte
	// thinking reports whether the last inspected chunk had a reasoning event
	// with its text hidden, as Claude sends while it thinks.
	thinking bool
}

type streamKind uint8

const (
	streamMetadata streamKind = iota
	streamOutputReady
	streamEmptyEnd
	streamUnclassified
	streamInspectionLimit
)

func (s *streamOpening) hold(payload []byte) bool {
	if len(payload) > maxStartupBytes-s.size || len(s.held) == maxStartupChunks {
		return false
	}
	s.held = append(s.held, payload)
	s.size += len(payload)
	return true
}

func (s *streamOpening) inspect(payload []byte) (streamKind, error) {
	if len(payload) > maxStartupBytes-s.size {
		return streamInspectionLimit, nil
	}
	if len(s.pending) == 0 {
		trimmed := bytes.TrimSpace(payload)
		if len(trimmed) == 0 || completeStreamJSON(trimmed) {
			return s.event("", trimmed)
		}
	} else {
		// CPA can end a chunk at a field boundary without a line break, or
		// split a field/JSON value mid-line. Only infer a newline when a new
		// field really starts. These bytes are never forwarded to the client.
		if s.pending[len(s.pending)-1] != '\n' && s.pending[len(s.pending)-1] != '\r' &&
			len(payload) != 0 && payload[0] != '\n' && payload[0] != '\r' && startsSSEField(bytes.TrimLeft(payload, " \t")) {
			s.pending = append(s.pending, '\n')
		}
		payload = append(s.pending, payload...)
		s.pending = nil
	}
	var event string
	var data []byte
	frameStart := 0
	for offset := 0; offset < len(payload); {
		n := bytes.IndexByte(payload[offset:], '\n')
		terminated := n >= 0
		end := len(payload)
		if terminated {
			end = offset + n
		}
		line := bytes.TrimSpace(payload[offset:end])
		if len(line) == 0 {
			if event != "" || len(data) > 0 {
				// A delimited but invalid frame may be meaningful; never replay
				// the request just because this frame could not be classified.
				return streamUnclassified, nil
			}
			frameStart = end + 1
		} else {
			switch {
			case line[0] == ':', bytes.HasPrefix(line, []byte("id:")), bytes.HasPrefix(line, []byte("retry:")):
				if event == "" && len(data) == 0 {
					frameStart = end + 1
				}
			case bytes.HasPrefix(line, []byte("event:")):
				if len(data) != 0 {
					// A new event cannot complete the previous JSON value.
					return streamUnclassified, nil
				}
				event = string(bytes.TrimSpace(line[len("event:"):]))
				if event == "" && !terminated {
					s.pending = bytes.Clone(payload[frameStart:])
					return streamMetadata, nil
				}
			case bytes.HasPrefix(line, []byte("data:")):
				part := bytes.TrimSpace(line[len("data:"):])
				if len(data) != 0 {
					data = append(data, '\n')
				}
				data = append(data, part...)
				// CPA can group multiple standalone data lines without blank
				// separators. A complete JSON value closes the event; an
				// incomplete value can continue on another data line.
				if completeStreamJSON(data) {
					kind, err := s.event(event, data)
					if err != nil || kind != streamMetadata {
						return kind, err
					}
					event, data = "", data[:0]
					frameStart = end + 1
				} else if len(data) == 0 && !terminated {
					s.pending = bytes.Clone(payload[frameStart:])
					return streamMetadata, nil
				}
			default:
				if !terminated && s.protocol == responses && partialSSEField(line) {
					s.pending = bytes.Clone(payload[frameStart:])
					return streamMetadata, nil
				}
				return streamUnclassified, nil
			}
		}
		offset = end + 1
	}
	if event != "" || len(data) > 0 {
		s.pending = bytes.Clone(payload[frameStart:])
	}
	return streamMetadata, nil
}

var sseFields = [][]byte{[]byte("event:"), []byte("data:"), []byte("id:"), []byte("retry:")}

func startsSSEField(line []byte) bool {
	for _, field := range sseFields {
		if bytes.HasPrefix(line, field) {
			return true
		}
	}
	return false
}

func partialSSEField(line []byte) bool {
	for _, field := range sseFields {
		if bytes.HasPrefix(field, line) {
			return true
		}
	}
	return false
}

func completeStreamJSON(data []byte) bool {
	return json.Valid(data) || bytes.Equal(data, []byte("[DONE]"))
}

func (s *streamOpening) event(name string, data []byte) (streamKind, error) {
	if bytes.Equal(data, []byte("[DONE]")) {
		return streamEmptyEnd, nil
	}
	if len(data) == 0 && name == "" {
		return streamMetadata, nil
	}
	var event struct {
		Type     string          `json:"type"`
		Object   string          `json:"object"`
		Text     json.RawMessage `json:"text"`
		Delta    json.RawMessage `json:"delta"`
		Item     json.RawMessage `json:"item"`
		Part     json.RawMessage `json:"part"`
		Response json.RawMessage `json:"response"`
		Error    json.RawMessage `json:"error"`
		Choices  []struct {
			Delta        map[string]json.RawMessage `json:"delta"`
			Message      json.RawMessage            `json:"message"`
			Text         json.RawMessage            `json:"text"`
			Logprobs     json.RawMessage            `json:"logprobs"`
			FinishReason string                     `json:"finish_reason"`
		} `json:"choices"`
	}
	if len(data) > 0 && json.Unmarshal(data, &event) != nil {
		return streamUnclassified, nil
	}
	if event.Type != "" {
		name = event.Type
	}
	if name == "error" || name == "response.error" || name == "response.failed" || hasStreamValue(event.Error) {
		// CPA usually reports these via chunk.Error. Preserve unclassified
		// in-band errors for the client rather than assuming they are transient.
		if status := streamErrorStatus(data); status != 0 && canTryNextCandidate(status) {
			return streamMetadata, statusFailure(status)
		}
		return streamUnclassified, nil
	}
	if s.protocol == responses {
		return responsesOpening(name, event.Item, event.Part, event.Response, event.Text, event.Delta), nil
	}
	if event.Object != "chat.completion.chunk" && event.Choices == nil {
		return streamUnclassified, nil
	}
	for _, choice := range event.Choices {
		switch choice.FinishReason {
		case "", "stop", "length":
		default:
			return streamOutputReady, nil // A safety stop or another meaningful finish reason.
		}
		if hasStreamValue(choice.Message) || hasStreamValue(choice.Text) || hasStreamValue(choice.Logprobs) {
			return streamOutputReady, nil
		}
		for field, value := range choice.Delta {
			if field != "role" && hasStreamValue(value) {
				return streamOutputReady, nil
			}
			if field == "reasoning_content" && string(value) == `""` {
				s.thinking = true
			}
		}
	}
	return streamMetadata, nil
}

func hasStreamValue(value json.RawMessage) bool {
	switch string(value) {
	case "", "null", `""`, "[]", "{}":
		return false
	}
	return true
}

func responsesOpening(name string, item, part, response, text, delta json.RawMessage) streamKind {
	switch name {
	case "response.created", "response.in_progress", "response.completed":
		var body struct {
			Output []json.RawMessage `json:"output"`
			Error  json.RawMessage   `json:"error"`
		}
		if json.Unmarshal(response, &body) != nil || hasStreamValue(body.Error) {
			return streamUnclassified
		}
		for _, item := range body.Output {
			if !emptyResponseItem(item) {
				return streamOutputReady
			}
		}
		if name == "response.completed" {
			return streamEmptyEnd
		}
		return streamMetadata
	case "response.output_item.added", "response.output_item.done":
		if emptyResponseItem(item) {
			return streamMetadata
		}
	case "response.content_part.added", "response.content_part.done":
		if emptyTextPart(part) {
			return streamMetadata
		}
	case "response.output_text.done":
		if !hasStreamValue(text) {
			return streamMetadata
		}
	case "response.output_text.delta":
		if !hasStreamValue(delta) {
			return streamMetadata
		}
	case "response.refusal.delta", "response.refusal.done",
		"response.reasoning_text.delta", "response.reasoning_text.done",
		"response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.function_call_arguments.delta", "response.function_call_arguments.done":
		return streamOutputReady
	default:
		return streamUnclassified
	}
	return streamOutputReady
}

func emptyResponseItem(raw json.RawMessage) bool {
	var item struct {
		Type             string            `json:"type"`
		Content          []json.RawMessage `json:"content"`
		Summary          json.RawMessage   `json:"summary"`
		EncryptedContent json.RawMessage   `json:"encrypted_content"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return false
	}
	switch item.Type {
	case "message":
		for _, part := range item.Content {
			if !emptyTextPart(part) {
				return false
			}
		}
		return true
	case "reasoning":
		return len(item.Content) == 0 && !hasStreamValue(item.Summary) && !hasStreamValue(item.EncryptedContent)
	}
	return false
}

func emptyTextPart(raw json.RawMessage) bool {
	var part struct {
		Type        string          `json:"type"`
		Text        json.RawMessage `json:"text"`
		Annotations json.RawMessage `json:"annotations"`
		Logprobs    json.RawMessage `json:"logprobs"`
	}
	return json.Unmarshal(raw, &part) == nil && part.Type == "output_text" &&
		!hasStreamValue(part.Text) && !hasStreamValue(part.Annotations) && !hasStreamValue(part.Logprobs)
}

// The native callback currently gives us a string, not a typed error. Use
// fixed categories for diagnostics only, and leave the routing status alone.
func streamFailureKind(message string) string {
	if len(message) > 16<<10 {
		return "unknown"
	}
	message = strings.TrimSpace(message)
	var body struct {
		Type     string          `json:"type"`
		Error    json.RawMessage `json:"error"`
		Response struct {
			Error json.RawMessage `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal([]byte(message), &body) == nil {
		for _, raw := range []json.RawMessage{body.Error, body.Response.Error} {
			if len(raw) != 0 && string(raw) != "null" {
				return "provider_error"
			}
		}
		switch body.Type {
		case "error", "response.failed":
			return "provider_error"
		}
		return "unknown"
	}
	switch message {
	case "stream error: stream disconnected before completion: stream closed before response.completed",
		"upstream stream closed before [DONE]",
		"xai stream error: stream closed before response.completed or response.incomplete":
		return "missing_completion"
	}
	lower := strings.ToLower(message)
	if lower == "unexpected eof" || lower == "eof" || strings.HasSuffix(lower, ": unexpected eof") ||
		strings.HasSuffix(lower, ": connection reset by peer") || strings.HasPrefix(lower, "websocket: close 1006 ") {
		return "connection_dropped"
	}
	return "unknown"
}

func candidateStreamError(message string) error {
	if status := streamErrorStatus([]byte(message)); status != 0 {
		return statusFailure(status)
	}
	return rpcFailure(502, "upstream_stream_failed", "The upstream stream ended with an error.")
}

func streamErrorStatus(data []byte) int {
	type detail struct {
		Code   json.RawMessage `json:"code"`
		Type   string          `json:"type"`
		Status int             `json:"status_code"`
	}
	var event struct {
		detail
		Error    detail `json:"error"`
		Response struct {
			Error detail `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		return 0
	}
	values := []detail{event.Response.Error, event.Error, event.detail}
	var billing, invalid bool
	for _, e := range values {
		if e.Status >= 400 && e.Status <= 599 && !canTryNextCandidate(e.Status) {
			return e.Status
		}
		billing = billing || e.Status == http.StatusPaymentRequired
		var code string
		_ = json.Unmarshal(e.Code, &code)
		for _, value := range []string{code, e.Type} {
			switch value {
			case "content_filter", "content_policy_violation", "safety_violation":
				return 400
			case "invalid_request_error":
				invalid = true
			case "payment_required", "insufficient_funds", "insufficient_credits", "credits_exhausted", "billing_hard_limit_reached":
				billing = true
			}
		}
	}
	// Some providers wrap a specific billing code in the generic invalid_request_error type.
	if billing {
		return http.StatusPaymentRequired
	}
	if invalid {
		return 400
	}
	for _, e := range values {
		if e.Status >= 400 && e.Status <= 599 {
			return e.Status
		}
		var code string
		_ = json.Unmarshal(e.Code, &code)
		for _, value := range []string{code, e.Type} {
			switch value {
			case "rate_limit_error", "rate_limit_exceeded":
				return 429
			case "server_error", "upstream_error", "overloaded_error", "service_unavailable", "unavailable":
				return 502
			case "timeout", "upstream_timeout":
				return 504
			}
		}
	}
	return 0
}
