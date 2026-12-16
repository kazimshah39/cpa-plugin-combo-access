package main

import (
	"net/http"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type backupWarning struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// backupHealth is advisory only. Ask CPA for runtime metadata, never credential
// contents. Warn only if all enabled credentials for a known provider need sign-in.
func (a *application) backupHealth(callback string) (pluginapi.ManagementResponse, error) {
	state := a.state.Load()
	if state == nil || state.unavailable || callback == "" {
		return managementError(http.StatusServiceUnavailable, "Backup health is unavailable.")
	}
	var reply struct {
		Files []struct {
			Provider      string `json:"provider"`
			StatusMessage string `json:"status_message"`
			Disabled      bool   `json:"disabled"`
			Unavailable   bool   `json:"unavailable"`
		} `json:"files"`
	}
	if a.call(pluginabi.MethodHostAuthList, map[string]string{"host_callback_id": callback}, &reply) != nil {
		return managementError(http.StatusServiceUnavailable, "Backup health is unavailable.")
	}
	type health struct{ enabled, signIn int }
	providers := map[string]health{}
	for _, auth := range reply.Files {
		if auth.Disabled || auth.Provider == "" {
			continue
		}
		provider := strings.ToLower(auth.Provider)
		value := providers[provider]
		value.enabled++
		// Exact CPA runtime status, not substring matching on provider errors.
		if auth.Unavailable && auth.StatusMessage == "unauthorized (refresh token invalid)" {
			value.signIn++
		}
		providers[provider] = value
	}
	var models []candidate
	var checkedCatalog bool
	warnings := map[string][]backupWarning{}
	for _, combo := range state.settings.Combos {
		if !combo.Enabled || len(state.plans[combo.ID]) < 2 {
			continue
		}
		for _, target := range state.plans[combo.ID][1:] {
			provider := target.Provider
			if provider == "" {
				if !checkedCatalog {
					models, _ = a.registeredModels(callback)
					checkedCatalog = true
				}
				// Do not warn for auto targets that could route to another provider.
				matches := 0
				for _, option := range models {
					if option.Model == target.Model {
						provider = option.Provider
						matches++
					}
				}
				if matches != 1 {
					continue
				}
			}
			value := providers[provider]
			warning := backupWarning{Provider: provider, Model: target.Model}
			if value.enabled > 0 && value.enabled == value.signIn && !slices.Contains(warnings[combo.ID], warning) {
				warnings[combo.ID] = append(warnings[combo.ID], warning)
			}
		}
	}
	return managementJSON(http.StatusOK, map[string]any{"sign_in_required": warnings})
}
