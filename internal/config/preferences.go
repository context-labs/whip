package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

var prefsMu sync.Mutex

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

func readClientPreferencesFile(dir string) (clientPreferences, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, ClientPreferencesFile))
	if errors.Is(err, os.ErrNotExist) {
		return clientPreferences{}, false, nil
	}
	if err != nil {
		return clientPreferences{}, false, err
	}
	var prefs clientPreferences
	if err := json.Unmarshal(data, &prefs); err != nil {
		return clientPreferences{}, false, err
	}
	return prefs, true, nil
}

func writeClientPreferencesFile(dir string, prefs clientPreferences) error {
	data, err := json.MarshalIndent(prefs, "", "  ")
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

func loadClientPreferences(c *Config) error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	prefs, exists, err := readClientPreferencesFile(dir)
	if err != nil || !exists {
		return err
	}
	c.Theme, c.Sidebar, c.Repl, c.Panel, c.Mouse, c.Thinking, c.CollapsePaste = prefs.Theme, prefs.Sidebar, prefs.Repl, prefs.Panel, prefs.Mouse, prefs.Thinking, prefs.CollapsePaste
	c.RecentModels = normalizeRecentModels(prefs.RecentModels)
	return nil
}

// LoadRecentModels reads the latest normalized recent-model list from
// client-preferences.json. The bool reports whether client-preferences.json
// existed and was decoded cleanly.
func LoadRecentModels() ([]RecentModel, bool) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	dir, err := Dir()
	if err != nil {
		return nil, false
	}
	prefs, exists, err := readClientPreferencesFile(dir)
	if err != nil || !exists {
		return nil, false
	}
	return normalizeRecentModels(prefs.RecentModels), true
}

// SaveRecentModels merges routes (most recent first) into the latest on-disk
// client-preferences.json without overwriting unrelated preference fields or
// recent models written by other sessions, and refreshes c.RecentModels.
func (c *Config) SaveRecentModels(routes ...RecentModel) error {
	if c == nil {
		return nil
	}
	incoming := normalizeRecentModels(routes)
	if len(incoming) == 0 {
		return nil
	}
	prefsMu.Lock()
	defer prefsMu.Unlock()
	dir, err := Dir()
	if err != nil {
		return err
	}
	prefs, exists, err := readClientPreferencesFile(dir)
	if err != nil {
		return err
	}
	if !exists {
		prefs = preferencesFromConfig(c)
	}
	existing := normalizeRecentModels(prefs.RecentModels)
	merged := make([]RecentModel, 0, len(incoming)+len(existing))
	merged = append(merged, incoming...)
	merged = append(merged, existing...)
	next := normalizeRecentModels(merged)
	c.RecentModels = next
	if exists && slices.Equal(existing, next) {
		return nil
	}
	prefs.RecentModels = next
	return writeClientPreferencesFile(dir, prefs)
}

// SavePreferences saves client presentation state without reading or writing
// the runtime configuration. Existing global preferences are fallback values
// until the client first writes this file.
func (c *Config) SavePreferences() error {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	dir, err := Dir()
	if err != nil {
		return err
	}
	return writeClientPreferencesFile(dir, preferencesFromConfig(c))
}
