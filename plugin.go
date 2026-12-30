package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const pluginID = "cpa-combo-access"
const version = "0.2.4"
const managementBase = "/v0/management/plugins/" + pluginID
const resourceBase = "/v0/resource/plugins/" + pluginID
const openAI = "openai"
const responses = "openai-response"
const requestedModelKey = "requested_model"

var formats = []string{openAI, responses}
var app = &application{call: nativeCall}

type rpcError struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

func (e *rpcError) Error() string { return e.Message }

func rpcFailure(status int, code, message string) error {
	return &rpcError{Code: code, Message: message, HTTPStatus: status}
}

type application struct {
	call     func(string, any, any) error
	mu       sync.Mutex
	path     string
	reserved map[string]bool
	state    atomic.Pointer[snapshot]
	usage    tokenStore
	streamMu sync.Mutex
	draining bool
	streams  sync.WaitGroup
}

func (a *application) drain() {
	a.streamMu.Lock()
	a.draining = true
	a.streamMu.Unlock()
	a.streams.Wait()
	a.usage.close()
}

func (a *application) configure(raw []byte) error {
	var req struct {
		ConfigYAML []byte `json:"config_yaml"`
		Schema     uint32 `json:"schema_version"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	if req.Schema < pluginabi.SchemaVersion {
		return errors.New("CPA Combo Access needs CLIProxyAPI RPC schema 11")
	}
	cfg := struct {
		StateFile       string   `yaml:"state_file"`
		ReservedAliases []string `yaml:"reserved_aliases"`
	}{StateFile: "plugins/cpa-combo-access/settings.json"}
	if len(req.ConfigYAML) > 0 {
		if err := yaml.Unmarshal(req.ConfigYAML, &cfg); err != nil {
			return err
		}
	}
	if strings.TrimSpace(cfg.StateFile) == "" {
		return errors.New("state_file cannot be empty")
	}
	path, err := filepath.Abs(cfg.StateFile)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	reserved := map[string]bool{}
	for _, name := range cfg.ReservedAliases {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			reserved[name] = true
		}
	}
	if path == a.path {
		current := a.state.Load()
		if current.unavailable {
			if loaded, err := loadSettings(path); err == nil {
				for name := range loaded.byName {
					if reserved[name] {
						return fmt.Errorf("reserved alias %q conflicts with Combo Access settings", name)
					}
				}
				a.activate(loaded)
				current = loaded
			}
		}
		for name := range current.byName {
			if reserved[name] {
				return fmt.Errorf("reserved alias %q is already managed by Combo Access", name)
			}
		}
		a.reserved = reserved
		return nil
	}
	if a.path != "" {
		return errors.New("changing state_file requires restarting CLIProxyAPI")
	}
	s, err := loadSettings(path)
	if errors.Is(err, os.ErrNotExist) {
		s, err = compileSettings(emptySettings())
		if err == nil {
			err = persistSettings(path, s.settings)
		}
	}
	if err != nil {
		// Register and deny rather than losing the interceptor on a bad settings file.
		a.path = path
		a.reserved = reserved
		a.state.Store(&snapshot{unavailable: true})
		return nil
	}
	for name := range s.byName {
		if reserved[name] {
			return fmt.Errorf("reserved alias %q conflicts with Combo Access settings", name)
		}
	}
	a.path = path
	a.reserved = reserved
	a.activate(s)
	return nil
}

// A broken usage file must not unload the access interceptor. Only keys with
// an allowance fail closed while their totals cannot be verified.
func (a *application) activate(s *snapshot) {
	if len(s.settings.Limits) != 0 {
		_ = a.usage.open(a.path, false)
	}
	a.state.Store(s)
}

func registration() any {
	return map[string]any{
		"schema_version": pluginabi.SchemaVersion,
		"metadata":       pluginapi.Metadata{Name: "Combo Access", Version: version, Author: "CPA Combo Access contributors", GitHubRepository: "https://github.com/kazimshah39/cpa-plugin-combo-access", ConfigFields: []pluginapi.ConfigField{{Name: "state_file", Type: "string", Description: "Path to the persistent Combo Access settings file."}, {Name: "reserved_aliases", Type: "array", Description: "Model names managed by other plugins; Combo Access cannot take them over."}}},
		"capabilities":   map[string]any{"model_registrar": true, "model_router": true, "executor": true, "executor_model_scope": "static", "executor_input_formats": formats, "executor_output_formats": formats, "request_interceptor": true, "request_interceptor_omit_body_before": true, "request_interceptor_omit_body_after": true, "response_interceptor": true, "management_api": true, "usage_plugin": true},
	}
}

func (a *application) handle(method string, raw []byte) (any, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := a.configure(raw); err != nil {
			return nil, err
		}
		return registration(), nil
	case pluginabi.MethodPluginQuiesce, pluginabi.MethodPluginShutdown:
		// Host cancellation closes pending callbacks; never wait inside this RPC.
		a.streamMu.Lock()
		a.draining = true
		a.streamMu.Unlock()
		return struct{}{}, nil
	case pluginabi.MethodModelRegister:
		models := []pluginapi.ModelInfo{}
		if s := a.state.Load(); s != nil {
			for _, c := range s.settings.Combos {
				if c.Enabled {
					models = append(models, pluginapi.ModelInfo{ID: c.Name, Object: "model", OwnedBy: pluginID, Name: c.Name, DisplayName: c.Name, UserDefined: true, SupportedGenerationMethods: []string{"chat"}})
				}
			}
		}
		return pluginapi.ModelRegistrationResponse{Provider: pluginID, Models: models}, nil
	case pluginabi.MethodModelRoute:
		var req pluginapi.ModelRouteRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		s := a.state.Load()
		if s != nil {
			if _, ok := s.byName[strings.ToLower(strings.TrimSpace(req.RequestedModel))]; ok {
				return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: pluginID}, nil
			}
		}
		return pluginapi.ModelRouteResponse{}, nil
	case pluginabi.MethodExecutorIdentifier:
		return map[string]string{"identifier": pluginID}, nil
	case pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream:
		return a.execute(raw, method == pluginabi.MethodExecutorExecuteStream)
	case pluginabi.MethodExecutorCountTokens, pluginabi.MethodExecutorHTTPRequest:
		return nil, rpcFailure(400, "unsupported", "combo access does not support this execution endpoint")
	case pluginabi.MethodRequestInterceptBefore, pluginabi.MethodRequestInterceptAfter:
		return a.intercept(raw, method == pluginabi.MethodRequestInterceptBefore)
	case pluginabi.MethodUsageHandle:
		return struct{}{}, a.recordUsage(raw)
	case pluginabi.MethodResponseInterceptAfter:
		return a.catalog(raw)
	case pluginabi.MethodManagementRegister:
		return managementRegistration(), nil
	case pluginabi.MethodManagementHandle:
		return a.management(raw)
	default:
		return nil, rpcFailure(400, "unknown_method", "unknown plugin operation")
	}
}

func metaString(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return strings.TrimSpace(v)
}
func caller(m map[string]any) string { return metaString(m, pluginapi.CallerScopeMetadataKey) }

func (a *application) intercept(raw []byte, before bool) (any, error) {
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	model := strings.TrimSpace(req.RequestedModel)
	if model == "" {
		model = strings.TrimSpace(req.Model)
	}
	scope := caller(req.Metadata)
	if s := a.state.Load(); s != nil && s.allows(scope, model) {
		if limit, limited := s.settings.Limits[scope]; before && limited {
			return a.checkAllowance(scope, limit), nil
		}
		return pluginapi.RequestInterceptResponse{}, nil
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"type": "permission_error", "code": "model_access_denied", "message": "This API key cannot call the requested model or combo."}})
	return pluginapi.RequestInterceptResponse{Terminate: true, StatusCode: 403, ResponseHeaders: http.Header{"Content-Type": {"application/json"}}, ResponseBody: body}, nil
}

func (a *application) catalog(raw []byte) (any, error) {
	if bytes.HasPrefix(raw, []byte(`{"Kind":"execution",`)) || bytes.HasPrefix(raw, []byte(`{"Kind":"count_tokens",`)) {
		return pluginapi.ResponseInterceptResponse{}, nil
	}
	var req pluginapi.ResponseInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if req.Kind != pluginapi.ResponseInterceptKindModelList {
		return pluginapi.ResponseInterceptResponse{}, nil
	}
	prop := "data"
	if req.SourceFormat == "gemini" {
		prop = "models"
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(req.Body, &payload); err != nil || payload == nil {
		payload = map[string]json.RawMessage{}
	}
	var rows []json.RawMessage
	_ = json.Unmarshal(payload[prop], &rows)
	s := a.state.Load()
	scope := caller(req.Metadata)
	filtered := make([]json.RawMessage, 0, len(rows))
	seen := map[string]bool{}
	first, last := "", ""
	for _, item := range rows {
		var m struct {
			ID      string
			Name    string
			Slug    string
			OwnedBy string `json:"owned_by"`
		}
		if json.Unmarshal(item, &m) != nil {
			continue
		}
		name := m.ID
		if name == "" {
			name = m.Slug
		}
		if req.SourceFormat == "gemini" {
			name = strings.TrimPrefix(m.Name, "models/")
		}
		if name == "" || m.OwnedBy == pluginID || s == nil || !s.allows(scope, name) {
			continue
		}
		// Combo listings are generated from the same snapshot as authorization.
		if _, own := s.byName[strings.ToLower(name)]; own {
			continue
		}
		filtered = append(filtered, item)
		seen[name] = true
		if first == "" {
			first = name
		}
		last = name
	}
	// Only add aliases for protocols this executor supports.
	if s != nil && (req.SourceFormat == openAI || req.SourceFormat == responses) {
		list := []string{}
		for _, c := range s.byName {
			name := c.Name
			if !seen[name] && s.allows(scope, name) {
				list = append(list, name)
			}
		}
		// The read-only auth-model callback can also run from a model-list
		// interceptor, which does not receive a host callback ID.
		var available modelAvailability
		if len(list) > 0 {
			available, _ = a.modelAvailability("")
		}
		slices.Sort(list)
		for _, name := range list {
			plan := s.plans[s.byName[strings.ToLower(name)].ID]
			if len(plan) == 0 || (available != nil && !available.hasCandidate(plan)) {
				continue
			}
			row, _ := json.Marshal(map[string]string{"id": name, "object": "model", "owned_by": pluginID})
			filtered = append(filtered, row)
		}
	}
	payload[prop], _ = json.Marshal(filtered)
	if req.SourceFormat == "claude" {
		payload["first_id"], _ = json.Marshal(first)
		payload["last_id"], _ = json.Marshal(last)
	}
	body, err := json.Marshal(payload)
	return pluginapi.ResponseInterceptResponse{Body: body, Headers: http.Header{"Cache-Control": {"private, no-store"}}, ClearHeaders: []string{"Content-Length", "ETag"}}, err
}
