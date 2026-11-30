package main

import (
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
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
			{Method: "GET", Path: managementBase + "/models"},
		},
		Resources: []pluginapi.ResourceRoute{
			{Path: "/settings", Menu: "CPA Combo Access", Description: "Manage model combos and API key access."},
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
		case managementBase + "/models":
			models, err := a.registeredModels(req.HostCallbackID)
			if err != nil {
				return managementError(503, "CPA's model catalog is not available. Try again.")
			}
			return managementJSON(200, map[string][]candidate{"models": models})
		}
	}
	if req.Method == http.MethodPut && req.Path == managementBase+"/settings" {
		return a.update(req)
	}
	return managementError(404, "Page not found.")
}

func (a *application) registeredModels(callback string) ([]candidate, error) {
	if callback == "" {
		return nil, errors.New("missing CPA callback")
	}
	var response pluginapi.HostAuthModelsResponse
	if err := a.call(pluginabi.MethodHostAuthModels, map[string]string{"host_callback_id": callback}, &response); err != nil {
		return nil, err
	}
	seen := map[candidate]bool{}
	list := []candidate{}
	for _, creds := range response.Credentials {
		provider := strings.ToLower(strings.TrimSpace(creds.Provider))
		if !validProviderID(provider) || provider == "" {
			continue
		}
		for _, name := range creds.Models {
			option := candidate{Model: name, Provider: provider}
			if validModelID(name) && !seen[option] {
				seen[option] = true
				list = append(list, option)
			}
		}
	}
	slices.SortFunc(list, func(a, b candidate) int {
		if byModel := strings.Compare(a.Model, b.Model); byModel != 0 {
			return byModel
		}
		return strings.Compare(a.Provider, b.Provider)
	})
	return list, nil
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
	catalog := map[string]bool{}
	// Policy-only saves remain available while the upstream catalog is unavailable.
	if combosChanged(s.Combos, current.settings.Combos) {
		list, err := a.registeredModels(req.HostCallbackID)
		if err != nil {
			return managementError(503, "Could not check for model name conflicts. Try again.")
		}
		available := make(map[candidate]bool, len(list))
		for _, option := range list {
			catalog[strings.ToLower(option.Model)] = true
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
	for name := range a.reserved {
		catalog[name] = true
	}
	next, err := compileSettings(s, catalog)
	if err != nil {
		return managementError(422, err.Error())
	}
	next.settings.Revision++
	if err = persistSettings(a.path, next.settings); err != nil {
		return managementError(500, "Could not save settings; existing rules are still active.")
	}
	a.state.Store(next)
	return managementJSON(200, next.settings)
}

func combosChanged(a, b []combo) bool {
	return !slices.EqualFunc(a, b, func(x, y combo) bool {
		return x.ID == y.ID && x.Name == y.Name && x.Enabled == y.Enabled && slices.Equal(x.Models, y.Models)
	})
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
