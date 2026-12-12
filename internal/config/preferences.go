package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ClientPreferencesFile is separate from host-owned runtime configuration so a
// stale UI cannot overwrite newly saved provider credentials or runtime options.
const ClientPreferencesFile = "client-preferences.json"

// MaxRecentModels caps how many recently used model routes are retained in
// client-preferences.json.
const MaxRecentModels = 5

// RecentModel identifies a previously selected model/provider route for MRU
// ordering in client model pickers.
type RecentModel struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
}

type clientPreferences struct {
	Theme         string        `json:"theme"`
	Sidebar       *bool         `json:"sidebar"`
	Repl          *bool         `json:"repl"`
	Panel         string        `json:"panel"`
	Mouse         *bool         `json:"mouse"`
	Thinking      *bool         `json:"thinking"`
	CollapsePaste *bool         `json:"collapse_paste"`
	RecentModels  []RecentModel `json:"recent_models,omitempty"`
}

func normalizeRecentModels(in []RecentModel) []RecentModel {
	if len(in) == 0 {
		return nil
	}
	out := make([]RecentModel, 0, min(len(in), MaxRecentModels))
	seen := make(map[RecentModel]struct{}, len(in))
	for _, entry := range in {
		route := RecentModel{
			Model:    strings.TrimSpace(entry.Model),
			Provider: strings.TrimSpace(entry.Provider),
		}
		if route.Model == "" || route.Provider == "" {
			continue
		}
		if _, dup := seen[route]; dup {
			continue
		}
		seen[route] = struct{}{}
		out = append(out, route)
		if len(out) == MaxRecentModels {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// RecordRecentModel prepends (model, provider) to c.RecentModels, promoting any
// existing entry to the front and capping the list at MaxRecentModels. It
// reports whether the list changed.
func (c *Config) RecordRecentModel(model, provider string) bool {
	if c == nil {
		return false
	}
	route := RecentModel{
		Model:    strings.TrimSpace(model),
		Provider: strings.TrimSpace(provider),
	}
	if route.Model == "" || route.Provider == "" {
		return false
	}
	next := make([]RecentModel, 0, len(c.RecentModels)+1)
	next = append(next, route)
	next = append(next, c.RecentModels...)
	next = normalizeRecentModels(next)
	if slices.Equal(c.RecentModels, next) {
		return false
	}
	c.RecentModels = next
	return true
}

func preferencesFromConfig(c *Config) clientPreferences {
	return clientPreferences{
		Theme:         c.Theme,
		Sidebar:       c.Sidebar,
		Repl:          c.Repl,
		Panel:         c.Panel,
		Mouse:         c.Mouse,
		Thinking:      c.Thinking,
		CollapsePaste: c.CollapsePaste,
		RecentModels:  normalizeRecentModels(c.RecentModels),
	}
}

func loadClientPreferences(c *Config) error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(dir, ClientPreferencesFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var prefs clientPreferences
	if err := json.Unmarshal(data, &prefs); err != nil {
		return err
	}
	c.Theme, c.Sidebar, c.Repl, c.Panel, c.Mouse, c.Thinking, c.CollapsePaste = prefs.Theme, prefs.Sidebar, prefs.Repl, prefs.Panel, prefs.Mouse, prefs.Thinking, prefs.CollapsePaste
	c.RecentModels = normalizeRecentModels(prefs.RecentModels)
	return nil
}

// SavePreferences saves client presentation state without reading or writing
// the runtime configuration. Existing global preferences are fallback values
// until the client first writes this file.
func (c *Config) SavePreferences() error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(preferencesFromConfig(c), "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".client-preferences-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dir, ClientPreferencesFile))
}
