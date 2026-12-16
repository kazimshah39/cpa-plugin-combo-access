package main

import (
	"errors"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// CPA unregisters models for disabled or removed credentials. This tests
// registration, not live health: cooldowns and upstream errors stay with CPA.
type modelAvailability map[candidate]bool

func (a *application) modelAvailability(callback string) (modelAvailability, error) {
	var response pluginapi.HostAuthModelsResponse
	if err := a.call(pluginabi.MethodHostAuthModels, map[string]string{"host_callback_id": callback}, &response); err != nil {
		return nil, err
	}
	if response.Credentials == nil {
		return nil, errors.New("CPA did not return a credential model list")
	}
	available := modelAvailability{}
	for _, creds := range response.Credentials {
		provider := strings.ToLower(strings.TrimSpace(creds.Provider))
		if provider == "" || !validProviderID(provider) {
			continue
		}
		for _, model := range creds.Models {
			if validModelID(model) {
				available[candidate{Model: model, Provider: provider}] = true
				available[candidate{Model: model}] = true // Legacy entries use CPA's provider selection.
			}
		}
	}
	return available, nil
}

func (available modelAvailability) filter(plan []candidate) []candidate {
	result := make([]candidate, 0, len(plan))
	for _, target := range plan {
		if available[target] {
			result = append(result, target)
		}
	}
	return result
}

func (available modelAvailability) hasCandidate(plan []candidate) bool {
	return slices.ContainsFunc(plan, func(target candidate) bool { return available[target] })
}

func (a *application) registeredModels(callback string) ([]candidate, error) {
	if callback == "" {
		return nil, errors.New("missing CPA callback")
	}
	available, err := a.modelAvailability(callback)
	if err != nil {
		return nil, err
	}
	list := []candidate{}
	for option := range available {
		if option.Provider != "" {
			list = append(list, option)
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
