package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const settingsVersion = 1
const maxSettingsSize = 1 << 20

var (
	aliasPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
	idPattern    = regexp.MustCompile(`^[a-f0-9]{32}$`)
	scopePattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

type combo struct {
	ID      string      `json:"id"`
	Name    string      `json:"name"`
	Enabled bool        `json:"enabled"`
	Models  []candidate `json:"models"`
}

// A fallback entry is either a model (optionally pinned) or a stable combo ID.
// Keep reading and writing the original bare-model form for unpinned models.
type candidate struct {
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	ComboID  string `json:"combo_id,omitempty"`
}

func (c *candidate) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		*c = candidate{}
		return json.Unmarshal(raw, &c.Model)
	}
	type wire candidate
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode((*wire)(c))
}

func (c candidate) MarshalJSON() ([]byte, error) {
	if c.Provider == "" && c.ComboID == "" {
		return json.Marshal(c.Model)
	}
	type wire candidate
	return json.Marshal(wire(c))
}

type grants struct {
	Combos       []string `json:"combos"`
	DirectModels []string `json:"direct_models"`
}

type settings struct {
	Version  int                   `json:"version"`
	Revision uint64                `json:"revision"`
	Combos   []combo               `json:"combos"`
	Keys     map[string]grants     `json:"keys"`
	Limits   map[string]tokenLimit `json:"limits,omitempty"`
}

type compiledGrants struct{ combos, models map[string]bool }

type snapshot struct {
	unavailable bool
	settings    settings
	byName      map[string]combo       // Lowercase lookup keys; combo.Name is the exact API ID.
	plans       map[string][]candidate // Indexed by combo ID; contains only concrete model targets.
	keys        map[string]compiledGrants
}

func emptySettings() settings {
	return settings{Version: settingsVersion, Combos: []combo{}, Keys: map[string]grants{}}
}

func compileSettings(s settings) (*snapshot, error) {
	if s.Version != settingsVersion {
		return nil, fmt.Errorf("settings version must be %d", settingsVersion)
	}
	if len(s.Combos) > 250 || len(s.Keys) > 2500 || len(s.Limits) > 2500 {
		return nil, errors.New("too many combos or key policies")
	}
	for scope, limit := range s.Limits {
		if !scopePattern.MatchString(scope) || !limit.valid() {
			return nil, errors.New("invalid token limit: choose a positive whole number and a daily, weekly, monthly or never reset")
		}
	}
	if s.Combos == nil {
		s.Combos = []combo{}
	}
	if s.Keys == nil {
		s.Keys = map[string]grants{}
	}
	result := &snapshot{settings: s, byName: make(map[string]combo, len(s.Combos)), keys: make(map[string]compiledGrants, len(s.Keys))}
	byID := make(map[string]combo, len(s.Combos))
	for i, c := range s.Combos {
		nameKey := strings.ToLower(c.Name)
		if !aliasPattern.MatchString(c.Name) {
			return nil, fmt.Errorf("combo %d: use 1–80 characters, start with a letter or number, and use only A–Z, a–z, 0–9, hyphens, underscores, or dots", i+1)
		}
		if nameKey == "auto" {
			return nil, fmt.Errorf("combo name %q is reserved", c.Name)
		}
		if _, exists := byID[c.ID]; exists || !idPattern.MatchString(c.ID) {
			return nil, fmt.Errorf("combo %q has a missing or duplicate ID", c.Name)
		}
		if other, exists := result.byName[nameKey]; exists {
			return nil, fmt.Errorf("A Combo Access combo named %q already exists", other.Name)
		}
		if len(c.Models) > 20 || (c.Enabled && len(c.Models) == 0) {
			return nil, fmt.Errorf("combo %q must have 1 to 20 entries when enabled", c.Name)
		}
		if c.Models == nil {
			c.Models = []candidate{}
			s.Combos[i] = c
		}
		byID[c.ID] = c
		result.byName[nameKey] = c
	}
	for _, c := range s.Combos {
		seen := map[candidate]bool{}
		for _, target := range c.Models {
			if seen[target] {
				return nil, fmt.Errorf("combo %q contains a duplicate entry", c.Name)
			}
			seen[target] = true
			if target.ComboID != "" {
				if target.Model != "" || target.Provider != "" {
					return nil, fmt.Errorf("combo %q: an entry cannot specify both a model and a combo", c.Name)
				}
				if _, found := byID[target.ComboID]; !found {
					return nil, fmt.Errorf("combo %q references a missing combo; remove that entry first", c.Name)
				}
				continue
			}
			if !validModelID(target.Model) || !validProviderID(target.Provider) {
				return nil, fmt.Errorf("combo %q: invalid model or provider", c.Name)
			}
			if _, nested := result.byName[strings.ToLower(target.Model)]; nested {
				return nil, fmt.Errorf("combo %q: select %q as a combo instead of a model", c.Name, target.Model)
			}
		}
	}
	plans, err := compilePlans(s.Combos, byID)
	if err != nil {
		return nil, err
	}
	result.plans = plans
	for scope, g := range s.Keys {
		if !scopePattern.MatchString(scope) {
			return nil, errors.New("invalid key policy ID")
		}
		allowed := map[string]bool{}
		for _, id := range g.Combos {
			if _, found := byID[id]; !found || allowed[id] {
				return nil, errors.New("key policy references a missing or duplicate combo")
			}
			allowed[id] = true
		}
		if len(g.DirectModels) > 1000 {
			return nil, errors.New("too many direct model grants for one key")
		}
		models, err := modelSet(g.DirectModels)
		if err != nil {
			return nil, err
		}
		for name := range models {
			if _, exists := result.byName[strings.ToLower(name)]; exists {
				return nil, fmt.Errorf("%q is a combo, not a direct model", name)
			}
		}
		if g.Combos == nil {
			g.Combos = []string{}
		}
		if g.DirectModels == nil {
			g.DirectModels = []string{}
		}
		s.Keys[scope] = g
		result.keys[scope] = compiledGrants{combos: allowed, models: models}
	}
	return result, nil
}

func compilePlans(combos []combo, byID map[string]combo) (map[string][]candidate, error) {
	const maxDepth, maxAttempts = 8, 100
	plans := make(map[string][]candidate, len(combos))
	depths := make(map[string]int, len(combos))
	visiting := make(map[string]bool, maxDepth)
	var visit func(combo) error
	visit = func(c combo) error {
		if visiting[c.ID] {
			return fmt.Errorf("combo %q is part of a loop; a combo cannot contain itself, even indirectly", c.Name)
		}
		if depths[c.ID] > 0 {
			return nil
		}
		if len(visiting) == maxDepth {
			return fmt.Errorf("combos can be nested up to %d levels (including the parent)", maxDepth)
		}
		visiting[c.ID] = true
		defer delete(visiting, c.ID)
		depth := 1
		var plan []candidate
		seen := make(map[candidate]bool)
		add := func(target candidate) {
			if !seen[target] {
				seen[target] = true
				plan = append(plan, target)
			}
		}
		for _, target := range c.Models {
			if target.ComboID == "" {
				add(target)
			} else {
				child := byID[target.ComboID]
				if err := visit(child); err != nil {
					return err
				}
				depth = max(depth, 1+depths[child.ID])
				if depth > maxDepth {
					return fmt.Errorf("combos can be nested up to %d levels (including the parent)", maxDepth)
				}
				if child.Enabled {
					for _, leaf := range plans[child.ID] {
						add(leaf)
					}
				}
			}
			if len(plan) > maxAttempts {
				return fmt.Errorf("combo %q expands to more than %d model attempts", c.Name, maxAttempts)
			}
		}
		depths[c.ID], plans[c.ID] = depth, plan
		return nil
	}
	for _, c := range combos {
		if err := visit(c); err != nil {
			return nil, err
		}
	}
	return plans, nil
}

func modelSet(list []string) (map[string]bool, error) {
	set := make(map[string]bool, len(list))
	for _, m := range list {
		if !validModelID(m) || set[m] {
			return nil, errors.New("use unique, exact model IDs")
		}
		set[m] = true
	}
	return set, nil
}

func validModelID(s string) bool {
	return s != "" && len(s) <= 300 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\r\n\x00*?")
}

func validProviderID(s string) bool {
	return len(s) <= 200 && s == strings.TrimSpace(s) && s == strings.ToLower(s) && !strings.ContainsAny(s, "\r\n\x00*?")
}

func (s *snapshot) allows(scope, model string) bool {
	if s.unavailable {
		return false
	}
	if c, found := s.byName[strings.ToLower(model)]; found {
		return model == c.Name && c.Enabled && s.keys[scope].combos[c.ID]
	}
	if !scopePattern.MatchString(scope) {
		return len(s.keys) == 0 && len(s.settings.Limits) == 0
	}
	g, found := s.keys[scope]
	return !found || g.models[model]
}

func decodeSettings(raw []byte) (settings, error) {
	var s settings
	if len(raw) > maxSettingsSize {
		return s, errors.New("settings are too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return s, errors.New("expected one JSON document")
	}
	return s, nil
}

func loadSettings(path string) (*snapshot, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxSettingsSize+1))
	if err != nil {
		return nil, err
	}
	s, err := decodeSettings(raw)
	if err != nil {
		return nil, err
	}
	return compileSettings(s)
}

func persistSettings(path string, s settings) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if len(raw)+1 > maxSettingsSize {
		return errors.New("settings are too large")
	}
	dir := filepath.Dir(path)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".combo-access-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(append(raw, '\n')); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
