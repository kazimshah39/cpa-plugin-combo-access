package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestBackupHealthOnlyReportsConfirmedSignIn(t *testing.T) {
	id := strings.Repeat("1", 32)
	state, err := compileSettings(settings{Version: 1, Combos: []combo{{ID: id, Name: "Opus", Enabled: true,
		Models: []candidate{{Model: "primary", Provider: "codex"}, {Model: "backup", Provider: "claude"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	const broken = `{"provider":"claude","email":"private@example.test","unavailable":true,"status_message":"unauthorized (refresh token invalid)"}`
	for _, test := range []struct {
		name, files string
		want        string
	}{
		{"broken", broken, `{"sign_in_required":{"` + id + `":[{"provider":"claude","model":"backup"}]}}`},
		{"mixed", broken + `,{"provider":"claude"}`, `{"sign_in_required":{}}`},
		{"temporary", `{"provider":"claude","unavailable":true,"status_message":"temporarily unavailable"}`, `{"sign_in_required":{}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := application{call: func(method string, _, out any) error {
				if method != pluginabi.MethodHostAuthList {
					t.Fatalf("unexpected host call: %s", method)
				}
				return json.Unmarshal([]byte(`{"files":[`+test.files+`]}`), out)
			}}
			a.state.Store(state)
			resp, err := a.backupHealth("synthetic")
			if err != nil || resp.StatusCode != 200 || string(resp.Body) != test.want {
				t.Fatalf("unexpected health response: %d %s (%v)", resp.StatusCode, resp.Body, err)
			}
		})
	}
}

func TestDistinguishesHostCredentialSelectionFromUpstream503(t *testing.T) {
	for _, test := range []struct{ body, want string }{
		{"auth_unavailable: no auth available (providers=claude, model=backup)", "no_usable_credentials"},
		{"auth_not_found: no auth available (providers=claude, model=backup)", "no_usable_credentials"},
		{`{"error":{"message":"no auth available"}}`, "upstream_error"},
	} {
		err := rpcFailure(503, "host_call_failed", test.body)
		fields := candidateLogFields("Opus", candidate{}, 1, 2, 1, err, &attemptObservation{})
		if fields["reason"] != test.want || fields["status"] != 503 {
			t.Fatalf("reason/status = %s/%v, want %s/503", fields["reason"], fields["status"], test.want)
		}
	}
}
