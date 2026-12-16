package main

import (
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

//go:embed web/index.html web/app.js web/style.css
var web embed.FS

type managementRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id"`
}

func managementRegistration() pluginapi.ManagementRegistrationResponse {
	return pluginapi.ManagementRegistrationResponse{
		Routes: []pluginapi.ManagementRoute{
			{Method: "GET", Path: managementBase + "/settings"}, {Method: "PUT", Path: managementBase + "/settings"},
			{Method: "GET", Path: managementBase + "/models"}, {Method: "GET", Path: managementBase + "/backup-health"},
			{Method: "GET", Path: managementBase + "/usage"}, {Method: "PUT", Path: managementBase + "/usage/reset"},
			{Method: "GET", Path: managementBase + "/usage-summary"},
		},
		Resources: []pluginapi.ResourceRoute{
			{Path: "/settings", Menu: "Combo Access", Description: "Manage model combos and API key access."},
			{Path: "/app.js"}, {Path: "/style.css"},
		},
	}
}

func managementJSON(status int, result any) (pluginapi.ManagementResponse, error) {
	body, err := json.Marshal(result)
	return pluginapi.ManagementResponse{StatusCode: status, Body: body, Headers: http.Header{"Content-Type": {"application/json; charset=utf-8"}, "Cache-Control": {"no-store"}}}, err
}

func managementError(status int, message string) (pluginapi.ManagementResponse, error) {
	return managementJSON(status, map[string]string{"error": message})
}

func (a *application) management(raw []byte) (pluginapi.ManagementResponse, error) {
	var req managementRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return pluginapi.ManagementResponse{}, err
	}
	if req.Method == http.MethodGet {
		switch req.Path {
		case resourceBase + "/settings":
			return serveAsset("index.html", "text/html; charset=utf-8")
		case resourceBase + "/app.js":
			return serveAsset("app.js", "text/javascript; charset=utf-8")
		case resourceBase + "/style.css":
			return serveAsset("style.css", "text/css; charset=utf-8")
		case managementBase + "/settings":
			if s := a.state.Load(); s != nil && !s.unavailable {
				return managementJSON(200, s.settings)
			}
			return managementError(503, "Settings could not be loaded. Restore the settings file and restart CPA; requests are blocked until then.")
		case managementBase + "/usage-summary":
			s := a.state.Load()
			if s == nil || s.unavailable {
				return managementError(503, "Settings are unavailable.")
			}
			values, err := a.usage.summary(s.settings.Limits, time.Now())
			if err != nil {
				return managementError(503, "Token usage is unavailable. Check usage storage and reload.")
			}
			return managementJSON(200, map[string]any{"revision": s.settings.Revision, "usage": values})
		case managementBase + "/usage":
			return a.keyUsage(req.Query.Get("scope"), nil)
		case managementBase + "/backup-health":
			return a.backupHealth(req.HostCallbackID)
		case managementBase + "/models":
			models, err := a.registeredModels(req.HostCallbackID)
			if err != nil {
				return managementError(503, "CPA's model catalog is not available. Try again.")
			}
			return managementJSON(200, map[string][]candidate{"models": models})
		}
	}
	if req.Method == http.MethodPut && req.Path == managementBase+"/usage/reset" {
		var input struct {
			Scope    string  `json:"scope"`
			Revision *uint64 `json:"revision"`
		}
		if json.Unmarshal(req.Body, &input) != nil || input.Revision == nil {
			return managementError(400, "Specify a key and the current settings revision.")
		}
		return a.keyUsage(input.Scope, input.Revision)
	}
	if req.Method == http.MethodPut && req.Path == managementBase+"/settings" {
		return a.update(req)
	}
	return managementError(404, "Page not found.")
}

func (a *application) keyUsage(scope string, resetRevision *uint64) (pluginapi.ManagementResponse, error) {
	if !scopePattern.MatchString(scope) {
		return managementError(400, "Invalid key scope.")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.state.Load()
	if s == nil || s.unavailable {
		return managementError(503, "Settings are unavailable.")
	}
	if resetRevision != nil && *resetRevision != s.settings.Revision {
		return managementError(409, "Settings changed. Reload before resetting usage.")
	}
	limit, ok := s.settings.Limits[scope]
	if !ok {
		return managementError(404, "This key has no token limit.")
	}
	if resetRevision != nil && a.usage.reset(scope, time.Now()) != nil {
		return managementError(503, "Could not reset usage. Check usage storage and try again.")
	}
	v, err := a.usage.read(scope, limit, time.Now())
	if err != nil {
		return managementError(503, "Token usage is unavailable. Check usage storage and reload.")
	}
	return managementJSON(200, v)
}

func (a *application) update(req managementRequest) (pluginapi.ManagementResponse, error) {
	s, err := decodeSettings(req.Body)
	if err != nil {
		return managementError(400, "Invalid settings: "+err.Error())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.state.Load()
	if current == nil || current.unavailable || a.path == "" {
		return managementError(503, "Settings are unavailable.")
	}
	if s.Revision != current.settings.Revision {
		return managementError(409, "Someone else saved settings. Reload the page and try again.")
	}
	for _, c := range s.Combos {
		if a.reserved[strings.ToLower(c.Name)] {
			return managementError(422, fmt.Sprintf("%q is reserved for another router. Choose a different combo name.", c.Name))
		}
	}
	// Changing the display order or key grants does not change combo definitions.
	if comboDefinitionsChanged(s.Combos, current.settings.Combos) {
		list, err := a.registeredModels(req.HostCallbackID)
		if err != nil {
			return managementError(503, "Could not check for model name conflicts. Try again.")
		}
		available := make(map[candidate]bool, len(list))
		conflicts := make(map[string][]candidate)
		for _, option := range list {
			name := strings.ToLower(option.Model)
			conflicts[name] = append(conflicts[name], option)
			available[option] = true
			available[candidate{Model: option.Model}] = true // Older clients send just the model ID.
		}
		old := make(map[string]map[candidate]bool, len(current.settings.Combos))
		for _, c := range current.settings.Combos {
			known := make(map[candidate]bool, len(c.Models))
			for _, target := range c.Models {
				known[target] = true
			}
			old[c.ID] = known
		}
		for _, c := range s.Combos {
			if options := conflicts[strings.ToLower(c.Name)]; len(options) > 0 {
				providers := make([]string, 0, len(options))
				for _, option := range options {
					name := strings.TrimPrefix(option.Provider, "openai-compatible-")
					if name == "" {
						name = option.Provider
					}
					providers = append(providers, name)
				}
				slices.Sort(providers)
				return managementError(422, fmt.Sprintf("%q is already registered in CPA as model %q by %s. Choose a different combo name, or rename that model alias in Management Center first.", c.Name, options[0].Model, strings.Join(slices.Compact(providers), ", ")))
			}
			for _, target := range c.Models {
				if target.ComboID != "" || old[c.ID][target] || available[target] {
					continue
				}
				if target.Provider == "" {
					return managementError(422, fmt.Sprintf("Model %q is not in the CPA catalog.", target.Model))
				}
				return managementError(422, fmt.Sprintf("Provider %q does not list model %q.", target.Provider, target.Model))
			}
		}
	}
	next, err := compileSettings(s)
	if err != nil {
		return managementError(422, err.Error())
	}
	if len(next.settings.Limits) > 0 && a.usage.open(a.path, len(current.settings.Limits) == 0) != nil {
		return managementError(503, "Could not open token usage storage. Existing settings are unchanged.")
	}
	next.settings.Revision++
	if err = persistSettings(a.path, next.settings); err != nil {
		return managementError(500, "Could not save settings; existing rules are still active.")
	}
	a.state.Store(next)
	return managementJSON(200, next.settings)
}

func comboDefinitionsChanged(next, current []combo) bool {
	if len(next) != len(current) {
		return true
	}
	byID := make(map[string]combo, len(current))
	for _, c := range current {
		byID[c.ID] = c
	}
	for _, c := range next {
		old, found := byID[c.ID]
		if !found || c.Name != old.Name || c.Enabled != old.Enabled || !slices.Equal(c.Models, old.Models) {
			return true
		}
	}
	return false
}

func serveAsset(name, contentType string) (pluginapi.ManagementResponse, error) {
	body, err := web.ReadFile("web/" + name)
	if err != nil {
		return pluginapi.ManagementResponse{}, err
	}
	headers := http.Header{"Content-Type": {contentType}, "X-Content-Type-Options": {"nosniff"}, "Referrer-Policy": {"no-referrer"}, "Cache-Control": {"no-store"}}
	if name == "index.html" {
		var entropy [18]byte
		if _, err = rand.Read(entropy[:]); err != nil {
			return pluginapi.ManagementResponse{}, err
		}
		nonce := base64.RawStdEncoding.EncodeToString(entropy[:])
		body = []byte(strings.ReplaceAll(string(body), "{{NONCE}}", nonce))
		headers.Set("Content-Security-Policy", fmt.Sprintf("default-src 'none'; script-src 'nonce-%s'; style-src 'self'; connect-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'", nonce))
		headers.Set("X-Frame-Options", "SAMEORIGIN")
	}
	return pluginapi.ManagementResponse{StatusCode: 200, Headers: headers, Body: body}, nil
}
