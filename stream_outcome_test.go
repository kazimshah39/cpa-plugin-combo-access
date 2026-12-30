package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCandidateCloseOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		chunks  []pluginapi.HostModelStreamReadResponse
		readErr error
		emitErr error
		want    string
	}{
		{name: "empty", chunks: []pluginapi.HostModelStreamReadResponse{{Done: true}}, want: "empty_stream"},
		{name: "known failure", chunks: []pluginapi.HostModelStreamReadResponse{{Error: "unexpected EOF"}}, want: "failed_before_output"},
		{name: "read error uncertain", readErr: errors.New("read error"), want: ""},
		{name: "interrupted", chunks: []pluginapi.HostModelStreamReadResponse{{Payload: []byte(`{"choices":[{"delta":{"content":"hello"}}]}`)}, {Error: "unexpected EOF"}}, want: "interrupted"},
		{name: "emit failure", chunks: []pluginapi.HostModelStreamReadResponse{{Payload: []byte(`{"choices":[{"delta":{"content":"hello"}}]}`)}}, emitErr: errors.New("emit error"), want: "interrupted"},
		{name: "clean", chunks: []pluginapi.HostModelStreamReadResponse{{Payload: []byte(`{"choices":[{"delta":{"content":"hello"}}]}`)}, {Done: true}}, want: "forwarded"},
		{name: "tool output", chunks: []pluginapi.HostModelStreamReadResponse{{Payload: []byte(`{"choices":[{"delta":{"tool_calls":[{"id":"call1"}]}}]}`)}, {Done: true}}, want: "forwarded"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var closeRequest candidateCloseRequest
			closes := 0
			a := &application{call: func(method string, req, out any) error {
				switch method {
				case pluginabi.MethodHostModelExecuteStream:
					*out.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "candidate-1"}
				case pluginabi.MethodHostModelStreamRead:
					if tt.readErr != nil {
						return tt.readErr
					}
					*out.(*pluginapi.HostModelStreamReadResponse) = tt.chunks[0]
					tt.chunks = tt.chunks[1:]
				case pluginabi.MethodHostModelStreamClose:
					closes++
					closeRequest = req.(candidateCloseRequest)
				default:
					t.Fatalf("unexpected callback %s", method)
				}
				return nil
			}}
			var attempt attemptObservation
			_ = a.streamCandidate(context.Background(), hostRequest{}, func([]byte) error { return tt.emitErr }, &attempt)
			if closes != 1 || closeRequest.StreamID != "candidate-1" || closeRequest.Outcome != tt.want {
				t.Fatalf("close count=%d request=%+v want %q", closes, closeRequest, tt.want)
			}
			data, err := json.Marshal(closeRequest)
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			if len(decoded) != 1 && tt.want == "" || len(decoded) != 2 && tt.want != "" {
				t.Fatalf("unexpected fields: %s", data)
			}
		})
	}
}
