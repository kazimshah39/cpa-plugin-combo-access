package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestStreamFailureKind(t *testing.T) {
	for _, test := range []struct{ message, want string }{
		{`{"error":{"message":"provider-secret"}}`, "provider_error"},
		{`{"type":"response.failed","response":{"error":{"code":"internal_error"}}}`, "provider_error"},
		{`{"message":"unexpected EOF"}`, "unknown"},
		{`{"error":null}`, "unknown"},
		{"stream error: stream disconnected before completion: stream closed before response.completed", "missing_completion"},
		{"upstream stream closed before [DONE]", "missing_completion"},
		{"read tcp 127.0.0.1:7890: read: connection reset by peer", "connection_dropped"},
		{"unexpected EOF", "connection_dropped"},
		{"context canceled", "unknown"},
		{"unclassified provider-secret", "unknown"},
	} {
		if got := streamFailureKind(test.message); got != test.want {
			t.Errorf("streamFailureKind(%q) = %q, want %q", test.message, got, test.want)
		}
	}
}

func TestStreamOpening(t *testing.T) {
	for _, tt := range []struct {
		name, protocol string
		chunks         []string
		want           streamKind
		status         int
	}{
		{"chat role", openAI, []string{`{"choices":[{"delta":{"role":"assistant","content":""}}]}`}, streamMetadata, 0},
		{"chat tool", openAI, []string{`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call1"}]}}]}`}, streamOutputReady, 0},
		{"chat reasoning", openAI, []string{`{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`}, streamOutputReady, 0},
		{"chat cutoff", openAI, []string{`{"choices":[{"delta":{},"finish_reason":"content_filter"}]}`}, streamOutputReady, 0},
		{"responses created", responses, []string{"event: response.created\ndata: {\"response\":{\"output\":[]}}\n\n"}, streamMetadata, 0},
		{"responses split metadata", responses, []string{"eve", "nt: response.created\r\nda", "ta: {\"response\":{\"output\":[]}}\r\n\r\n"}, streamMetadata, 0},
		{"responses coalesced events", responses, []string{"event: response.created\ndata: {\"response\":{\"output\":[]}}\n\nevent: response.output_text.delta\ndata: {\"delta\":\"hello\"}\n\n"}, streamOutputReady, 0},
		{"responses split content", responses, []string{"data: {\"type\":\"response.output_text.", "delta\",\"delta\":\"hello\"}\n\n"}, streamOutputReady, 0},
		{"responses host field boundary", responses, []string{"event: response.output_text.delta", "data: {\"delta\":\"hello\"}"}, streamOutputReady, 0},
		{"responses without blank lines", responses, []string{"data: {\"type\":\"response.created\",\"response\":{\"output\":[]}}\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}"}, streamOutputReady, 0},
		{"responses multiline data", responses, []string{"data: {\"type\":\"response.output_text.delta\", ", "data: \"delta\":\"hello\"}\n\n"}, streamOutputReady, 0},
		{"responses split terminal output", responses, []string{"data: {\"type\":\"response.created\",\"response\":{\"output\":[]}}\nevent: response.completed", "data: {\"response\":{\"output\":[{\"type\":\"function_call\"}]}}"}, streamOutputReady, 0},
		{"responses empty end", responses, []string{`{"type":"response.completed","response":{"output":[]}}`}, streamEmptyEnd, 0},
		{"responses completed with output", responses, []string{`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}`}, streamOutputReady, 0},
		{"responses empty item", responses, []string{`{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":""}]}]}}`}, streamEmptyEnd, 0},
		{"responses empty text end", responses, []string{`{"type":"response.output_text.done","text":""}`}, streamMetadata, 0},
		{"responses tool starts output", responses, []string{`{"type":"response.output_item.added","item":{"type":"function_call","arguments":""}}`}, streamOutputReady, 0},
		{"transient SSE error", responses, []string{`data: {"type":"response.failed","response":{"error":{"code":"server_error"}}}`}, streamMetadata, 502},
		{"chat billing code", openAI, []string{`{"error":{"type":"invalid_request_error","code":"insufficient_funds"}}`}, streamMetadata, 402},
		{"responses billing type", responses, []string{`data: {"type":"response.failed","response":{"error":{"type":"insufficient_credits"}}}`}, streamMetadata, 402},
		{"explicit payment status", openAI, []string{`{"error":{"status_code":402}}`}, streamMetadata, 402},
		{"safety overrides billing signal", responses, []string{`data: {"type":"response.failed","response":{"error":{"type":"content_policy_violation","status_code":402}}}`}, streamUnclassified, 0},
		{"permission overrides billing signal", openAI, []string{`{"error":{"status_code":403,"code":"payment_required"}}`}, streamUnclassified, 0},
		{"don't guess from error text", openAI, []string{`{"error":{"type":"invalid_request_error","message":"insufficient_funds"}}`}, streamUnclassified, 0},
		{"unknown event", responses, []string{`data: {"type":"future.event","payload":5}`}, streamUnclassified, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &streamOpening{protocol: tt.protocol}
			for i, chunk := range tt.chunks {
				kind, err := s.inspect([]byte(chunk))
				if i < len(tt.chunks)-1 {
					if kind != streamMetadata || err != nil {
						t.Fatalf("premature classification %d, %v", kind, err)
					}
					continue
				}
				if kind != tt.want || (tt.status != 0 && (err == nil || statusCode(err) != tt.status)) || (tt.status == 0 && err != nil) {
					t.Fatalf("got kind %d and error %v, want kind %d and status %d", kind, err, tt.want, tt.status)
				}
			}
		})
	}
}

func TestAbandonedOpenClosesLateStream(t *testing.T) {
	release := make(chan struct{})
	closed := make(chan string, 1)
	a := &application{call: func(method string, req, out any) error {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			<-release
			*out.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "late"}
		case pluginabi.MethodHostModelStreamClose:
			closeReq := req.(candidateCloseRequest)
			if closeReq.Outcome != "" {
				t.Errorf("late stream outcome = %q", closeReq.Outcome)
			}
			closed <- closeReq.StreamID
		default:
			t.Errorf("unexpected host method: %s", method)
		}
		return nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	var observation attemptObservation
	err := a.streamCandidate(ctx, hostRequest{}, func([]byte) error {
		t.Error("abandoned stream emitted payload")
		return nil
	}, &observation)
	if observation.stage != "open" {
		t.Fatalf("want timeout while opening, got %s", observation.stage)
	}
	close(release)
	if err == nil || statusCode(err) != 504 {
		t.Fatalf("want startup timeout, got %v", err)
	}
	select {
	case id := <-closed:
		if id != "late" {
			t.Fatalf("closed unexpected stream %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("late stream was not closed")
	}
	a.drain()
}

func TestStreamPassesThroughStartupLimitWithoutFallback(t *testing.T) {
	held := []byte("data: {\"type\":\"response.created\",\"response\":{\"output\":[]}}")
	oversized := append([]byte(": "), bytes.Repeat([]byte{'x'}, maxStartupBytes)...)
	replies := []pluginapi.HostModelStreamReadResponse{
		{Payload: held}, {Payload: oversized}, {Error: `{"type":"server_error"}`, Done: true},
	}
	a := &application{call: func(method string, req, out any) error {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			*out.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "first"}
		case pluginabi.MethodHostModelStreamRead:
			*out.(*pluginapi.HostModelStreamReadResponse), replies = replies[0], replies[1:]
		case pluginabi.MethodHostModelStreamClose, pluginabi.MethodHostLog:
		default:
			t.Errorf("unexpected host method: %s", method)
		}
		return nil
	}}
	calls := 0
	var emitted [][]byte
	err := a.tryCandidates("", "combo", responses, []candidate{{Model: "first"}, {Model: "backup"}}, func(ctx context.Context, _ candidate, emit func([]byte) error, attempt *attemptObservation) error {
		calls++
		if calls > 1 {
			t.Fatal("an inspection limit must not trigger a retry or fallback")
		}
		return a.streamCandidate(ctx, hostRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{ExitProtocol: responses}}, emit, attempt)
	}, func(chunk []byte) error {
		emitted = append(emitted, chunk)
		return nil
	})
	a.drain()
	if len(emitted) != 2 || !bytes.Equal(emitted[0], held) || !bytes.Equal(emitted[1], oversized) {
		t.Fatal("pass-through did not preserve the original chunks")
	}
	if err == nil || err.Error() != "The model stopped before finishing. No further fallback was attempted." {
		t.Fatalf("expected an error after committing the stream, got %v", err)
	}
}

func TestStartupBufferBound(t *testing.T) {
	s := &streamOpening{}
	if !s.hold(bytes.Repeat([]byte{' '}, maxStartupBytes)) {
		t.Fatal("startup buffer rejected data within its byte limit")
	}
	if s.hold([]byte{' '}) {
		t.Fatal("startup buffer grew past its byte limit")
	}
}
