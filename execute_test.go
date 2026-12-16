package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestComboPreferredRetrySharesDeadline(t *testing.T) {
	var events []string
	a := &application{call: func(method string, req, _ any) error {
		if method != pluginabi.MethodHostLog {
			t.Fatalf("unexpected host method %s", method)
		}
		var fields struct{ Action string }
		message := req.(map[string]string)["message"]
		if !strings.HasPrefix(message, "combo-access: candidate routing ") {
			return nil
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(message, "combo-access: candidate routing ")), &fields); err != nil {
			t.Fatal(err)
		}
		events = append(events, fields.Action)
		return nil
	}}
	var models []string
	var deadline time.Time
	err := a.tryCandidates("test", "work", openAI, []candidate{{Model: "first"}, {Model: "backup"}}, func(ctx context.Context, target candidate, _ func([]byte) error, _ *attemptObservation) error {
		models = append(models, target.Model)
		d, ok := ctx.Deadline()
		switch len(models) {
		case 1:
			if !ok || time.Until(d) < 14*time.Second {
				t.Fatalf("missing startup window: %v", d)
			}
			deadline = d
		case 2:
			if !ok || !d.Equal(deadline) || time.Until(d) > comboStartupTimeout-preferredRetryDelay {
				t.Fatalf("retry did not share the original deadline: %v vs %v", d, deadline)
			}
		case 3:
			if ok {
				t.Fatal("final model should not inherit a startup deadline")
			}
			return statusFailure(429)
		}
		return rpcFailure(502, "host_call_failed", "upstream private text")
	}, func([]byte) error { return nil })
	if !reflect.DeepEqual(models, []string{"first", "first", "backup"}) || !reflect.DeepEqual(events, []string{"retry", "fallback"}) || statusCode(err) != 429 {
		t.Fatalf("models=%v events=%v error=%v", models, events, err)
	}
}

func TestPreferredRetryEligibility(t *testing.T) {
	for _, tt := range []struct {
		name      string
		remaining time.Duration
		err       error
		want      bool
	}{
		{"upstream 503", 12 * time.Second, statusFailure(503), true},
		{"late upstream 503", 9 * time.Second, statusFailure(503), false},
		{"expired", -time.Second, statusFailure(502), false},
		{"startup timeout", 12 * time.Second, startupTimedOut(), false},
		{"empty stream", 12 * time.Second, emptyStream(), false},
		{"startup busy", 12 * time.Second, rpcFailure(503, "combo_startup_busy", "busy"), false},
		{"payment", 12 * time.Second, statusFailure(402), false},
		{"rate limit", 12 * time.Second, statusFailure(429), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tt.remaining)
			defer cancel()
			if canRetryPreferred(ctx, tt.err) != tt.want {
				t.Fatalf("wanted eligibility %v", tt.want)
			}
		})
	}
}
