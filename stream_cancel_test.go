package main

import (
	"context"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestCancelledCandidateClosesOnceWithoutOutcome(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	closed := make(chan candidateCloseRequest, 2)
	a := &application{call: func(method string, req, out any) error {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			*out.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "cancelled-stream"}
		case pluginabi.MethodHostModelStreamRead:
			cancel()
			<-ctx.Done()
		case pluginabi.MethodHostModelStreamClose:
			closed <- req.(candidateCloseRequest)
		default:
			t.Fatalf("unexpected callback %s", method)
		}
		return nil
	}}
	var attempt attemptObservation
	if err := a.streamCandidate(ctx, hostRequest{}, func([]byte) error { t.Error("unexpected output"); return nil }, &attempt); err == nil {
		t.Fatal("expected timeout")
	}
	select {
	case req := <-closed:
		if req.StreamID != "cancelled-stream" || req.Outcome != "" {
			t.Fatalf("close: %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("missing close")
	}
	select {
	case req := <-closed:
		t.Fatalf("duplicate close: %+v", req)
	default:
	}
}
