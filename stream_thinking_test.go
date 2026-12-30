package main

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	hiddenThinkingChunk = `{"object":"chat.completion.chunk","choices":[{"delta":{"reasoning_content":""}}]}`
	roleChunk           = `{"object":"chat.completion.chunk","choices":[{"delta":{"role":"assistant","content":""}}]}`
	answerChunk         = `{"object":"chat.completion.chunk","choices":[{"delta":{"content":"answer"}}]}`
)

type timedChunk struct {
	after   time.Duration
	payload string
}

// runTimedStream plays chunks to a combo whose first model has a backup. A
// stream that runs out of chunks stays silent until the plugin closes it.
func runTimedStream(t *testing.T, chunks []timedChunk) (models []string, output string, firstEmit time.Duration, err error) {
	t.Helper()
	start := time.Now()
	closed := make(chan struct{})
	next := 0
	a := &application{call: func(method string, _, out any) error {
		switch method {
		case pluginabi.MethodHostModelExecuteStream:
			*out.(*pluginapi.HostModelStreamResponse) = pluginapi.HostModelStreamResponse{StatusCode: 200, StreamID: "thinking"}
		case pluginabi.MethodHostModelStreamRead:
			chunk := out.(*pluginapi.HostModelStreamReadResponse)
			if next == len(chunks) {
				<-closed
				chunk.Done = true
				return nil
			}
			c := chunks[next]
			next++
			select {
			case <-time.After(c.after):
				chunk.Payload = []byte(c.payload)
				chunk.Done = c.payload == answerChunk
			case <-closed:
				chunk.Done = true
			}
		case pluginabi.MethodHostModelStreamClose:
			close(closed)
		}
		return nil
	}}
	var sent strings.Builder
	err = a.tryCandidates("test", "work", openAI, []candidate{{Model: "thinker"}, {Model: "backup"}}, func(ctx context.Context, target candidate, emit func([]byte) error, attempt *attemptObservation) error {
		models = append(models, target.Model)
		if target.Model == "backup" {
			return emit([]byte("backup"))
		}
		return a.streamCandidate(ctx, hostRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{ExitProtocol: openAI}}, emit, attempt)
	}, func(data []byte) error {
		if sent.Len() == 0 {
			firstEmit = time.Since(start)
		}
		sent.Write(data)
		return nil
	})
	return models, sent.String(), firstEmit, err
}

func TestHiddenThinkingIsNotAStartupTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chunks := []timedChunk{{time.Second, roleChunk}}
		for range 20 {
			chunks = append(chunks, timedChunk{2 * time.Second, hiddenThinkingChunk})
		}
		chunks = append(chunks, timedChunk{2 * time.Second, answerChunk})
		models, output, firstEmit, err := runTimedStream(t, chunks)
		if err != nil || len(models) != 1 || !strings.HasPrefix(output, roleChunk) || !strings.HasSuffix(output, answerChunk) {
			t.Fatalf("models=%v output=%q err=%v", models, output, err)
		}
		if firstEmit < comboStartupTimeout || firstEmit > comboStartupTimeout+2*time.Second {
			t.Fatalf("held thinking released after %v", firstEmit)
		}
	})
}

func TestThinkingGapCanCrossTheStartupWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		models, output, _, err := runTimedStream(t, []timedChunk{{10 * time.Second, hiddenThinkingChunk}, {12 * time.Second, answerChunk}})
		if err != nil || len(models) != 1 || !strings.HasSuffix(output, answerChunk) {
			t.Fatalf("models=%v output=%q err=%v", models, output, err)
		}
	})
}

func TestSilentStreamsStillFallBack(t *testing.T) {
	for name, tc := range map[string]struct {
		chunks []timedChunk
		want   time.Duration
	}{
		"role only":              {[]timedChunk{{time.Second, roleChunk}}, comboStartupTimeout},
		"silence after thinking": {[]timedChunk{{5 * time.Second, hiddenThinkingChunk}}, 5*time.Second + comboStartupTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				models, output, firstEmit, err := runTimedStream(t, tc.chunks)
				if err != nil || len(models) != 2 || output != "backup" || firstEmit != tc.want {
					t.Fatalf("models=%v output=%q after=%v err=%v", models, output, firstEmit, err)
				}
			})
		})
	}
}
