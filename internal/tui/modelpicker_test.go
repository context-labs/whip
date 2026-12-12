package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/context-labs/whip/internal/config"
	"github.com/context-labs/whip/internal/protocol"
)

func TestBuildModelItems(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"a": {BaseURL: "https://a"},
			"b": {BaseURL: "https://b"},
		},
		Models: map[string]config.Model{
			"zeta":  {Providers: []string{"b", "a"}}, // declared order kept
			"alpha": {Providers: []string{"a", "ghost"}},
		},
	}
	items := buildModelItems(cfg, nil)
	if len(items) != 3 {
		t.Fatalf("items: %+v", items)
	}
	// models sorted alphabetically
	if items[0].model != "alpha" || items[1].model != "zeta" {
		t.Fatalf("model order: %+v", items)
	}
	// provider order per model preserved
	if items[1].provider != "b" || items[2].provider != "a" {
		t.Fatalf("provider order: %+v", items)
	}
	if items[0].url != "https://a" {
		t.Fatalf("url: %+v", items[0])
	}
	for _, item := range items {
		if item.provider == "ghost" {
			t.Fatal("unavailable configured route remained selectable")
		}
	}
	if got := buildModelItems(&config.Config{}, nil); len(got) != 0 {
		t.Fatalf("empty config: %+v", got)
	}
}

func TestModelPickerFilter(t *testing.T) {
	p := &modelPicker{items: []modelItem{
		{model: "alpha", provider: "a"},
		{model: "beta", provider: "a"},
		{model: "beta", provider: "b"},
		{model: "gamma", provider: "c"},
	}}

	// no query: full list
	if got := len(p.view()); got != 4 {
		t.Fatalf("unfiltered view: %d", got)
	}

	// substring on model name, case-insensitive
	p.filter.query = "BET"
	p.applyQuery()
	if got := p.view(); len(got) != 2 || got[0].model != "beta" {
		t.Fatalf("filter by model: %+v", got)
	}

	// substring on provider name
	p.filter.query = "c"
	p.applyQuery()
	if got := p.view(); len(got) != 1 || got[0].provider != "c" {
		t.Fatalf("filter by provider: %+v", got)
	}

	// no match: empty view, not a crash
	p.filter.query = "zzz"
	p.applyQuery()
	if got := p.view(); len(got) != 0 {
		t.Fatalf("no-match view: %+v", got)
	}

	// clearing the query restores everything
	p.filter.query = ""
	p.applyQuery()
	if got := len(p.view()); got != 4 {
		t.Fatalf("cleared query view: %d", got)
	}
}

func TestModelPickerFuzzyFilter(t *testing.T) {
	p := &modelPicker{items: []modelItem{
		{model: "claude-opus-4", provider: "a"},
		{model: "gpt-5", provider: "openai"},
	}}

	// subsequence: "claudopus" skips the "-" and still matches
	p.filter.query = "claudopus"
	p.applyQuery()
	if got := p.view(); len(got) != 1 || got[0].model != "claude-opus-4" {
		t.Fatalf("subsequence filter: %+v", got)
	}

	// provider match ranks alongside model matches
	p.filter.query = "openai"
	p.applyQuery()
	if got := p.view(); len(got) != 1 || got[0].model != "gpt-5" {
		t.Fatalf("provider subsequence filter: %+v", got)
	}
}

func TestResolveModelFuzzy(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.Provider{"a": {BaseURL: "https://a"}},
		Models: map[string]config.Model{
			"claude-sonnet-4": {Providers: []string{"a"}},
			"claude-opus-4":   {Providers: []string{"a"}},
		},
	}

	// exact name passes through
	if got, ok, _ := resolveModelFuzzy(cfg, "claude-opus-4", nil); !ok || got != "claude-opus-4" {
		t.Fatalf("exact passthrough: %q %v", got, ok)
	}

	// unique substring resolves
	if got, ok, _ := resolveModelFuzzy(cfg, "sonnet", nil); !ok || got != "claude-sonnet-4" {
		t.Fatalf("substring resolve: %q %v", got, ok)
	}

	// ambiguous prefix reports candidates
	got, ok, alts := resolveModelFuzzy(cfg, "claude", nil)
	if ok || len(alts) != 2 {
		t.Fatalf("ambiguous resolve: %q %v %v", got, ok, alts)
	}

	// no match at all
	if _, ok, _ := resolveModelFuzzy(cfg, "zzz", nil); ok {
		t.Fatal("no-match should not resolve")
	}
}

func TestWithRecentModelsOrdersAndDeduplicates(t *testing.T) {
	items := []modelItem{
		{model: "alpha", provider: "a"},
		{model: "beta", provider: "a"},
		{model: "gamma", provider: "b", fromCatalog: true},
	}
	recent := []config.RecentModel{
		{Model: "missing", Provider: "gone"},
		{Model: "gamma", Provider: "b"},
		{Model: "beta", Provider: "a"},
		{Model: "gamma", Provider: "b"}, // duplicate skipped
	}
	got := withRecentModels(items, recent)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	if !got[0].recent || got[0].model != "gamma" || got[0].provider != "b" || !got[0].fromCatalog {
		t.Fatalf("first recent item = %+v", got[0])
	}
	if !got[1].recent || got[1].model != "beta" || got[1].provider != "a" {
		t.Fatalf("second recent item = %+v", got[1])
	}
	if got[2].recent || got[2].model != "alpha" || got[2].provider != "a" {
		t.Fatalf("remaining item = %+v", got[2])
	}
	if unchanged := withRecentModels(items, []config.RecentModel{{Model: "missing", Provider: "gone"}}); unchanged[0].model != "alpha" || unchanged[0].recent {
		t.Fatalf("unmatched recents should leave items unchanged: %+v", unchanged)
	}
}

func TestOpenModelPickerShowsRecentGroupAtTop(t *testing.T) {
	t.Setenv("WHIPCODE_HOME", t.TempDir())
	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"a": {BaseURL: "https://a"},
			"b": {BaseURL: "https://b"},
		},
		Models: map[string]config.Model{
			"alpha": {Providers: []string{"a"}},
			"zeta":  {Providers: []string{"b"}},
		},
		RecentModels: []config.RecentModel{
			{Model: "zeta", Provider: "b"},
		},
	}
	catalogs := map[string]config.Catalog{
		"b": {BaseURL: "https://b", Models: []config.ModelInfoLite{{ID: "catalog-model"}}},
	}
	m := &model{
		cfg:       cfg,
		catalogs:  catalogs,
		modelName: "zeta",
		provName:  "b",
		width:     80,
		height:    30,
	}
	m.openModelPicker(false)
	if m.mpicker == nil {
		t.Fatal("model picker did not open")
	}
	if m.mpicker.idx != 0 || !m.mpicker.items[0].recent || m.mpicker.items[0].model != "zeta" {
		t.Fatalf("expected active recent item at index 0, got idx=%d items=%+v", m.mpicker.idx, m.mpicker.items)
	}
	rendered := strings.Join(m.ocModelDialogRows(), "\n")
	recentPos := strings.Index(rendered, "Recent")
	provPos := strings.Index(rendered, "\n  a")
	if recentPos < 0 || (provPos >= 0 && recentPos > provPos) {
		t.Fatalf("expected Recent group before provider groups:\n%s", rendered)
	}
	if !strings.Contains(rendered, "zeta") || !strings.Contains(rendered, "alpha") {
		t.Fatalf("expected both recent and remaining models in dialog:\n%s", rendered)
	}

	// Filtering still matches provider name on promoted recent items.
	m.mpicker.filter.query = "b"
	m.mpicker.applyQuery()
	filtered := m.mpicker.view()
	if len(filtered) != 2 || filtered[0].model != "zeta" || !filtered[0].recent {
		t.Fatalf("expected recent match ranked first when filtering by provider: %+v", filtered)
	}
}

func TestModelUpdatedRecordsRecentModelsInPreferences(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WHIPCODE_HOME", home)
	cfg := &config.Config{
		Providers: map[string]config.Provider{
			"a": {BaseURL: "https://a"},
			"b": {BaseURL: "https://b"},
		},
		Models: map[string]config.Model{
			"alpha": {Providers: []string{"a"}},
			"zeta":  {Providers: []string{"b"}},
		},
	}
	m := &model{
		cfg:       cfg,
		modelName: "alpha",
		provName:  "a",
	}
	payload, err := json.Marshal(protocol.SessionUpdateEvent{Model: "zeta", Provider: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if handled, _ := m.applyClientLifecycle("session.model.updated", payload); !handled {
		t.Fatal("session.model.updated was not handled")
	}
	if len(cfg.RecentModels) != 2 ||
		cfg.RecentModels[0] != (config.RecentModel{Model: "zeta", Provider: "b"}) ||
		cfg.RecentModels[1] != (config.RecentModel{Model: "alpha", Provider: "a"}) {
		t.Fatalf("recent models = %+v", cfg.RecentModels)
	}
	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.RecentModels) != 2 || reloaded.RecentModels[0] != (config.RecentModel{Model: "zeta", Provider: "b"}) {
		t.Fatalf("persisted recent models = %+v", reloaded.RecentModels)
	}
}

func TestReloadSameRouteDoesNotRewriteRecentModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WHIPCODE_HOME", home)
	other, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	other.RecentModels = []config.RecentModel{
		{Model: "m1", Provider: "p1"},
		{Model: "m2", Provider: "p2"},
		{Model: "m3", Provider: "p3"},
		{Model: "m4", Provider: "p4"},
		{Model: "m5", Provider: "p5"},
	}
	if err := other.SavePreferences(); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		RecentModels: append([]config.RecentModel(nil), other.RecentModels...),
	}
	m := &model{
		cfg:       cfg,
		modelName: "active-elsewhere",
		provName:  "p0",
	}
	// Reload / compaction reconfigure emits session.model.updated with unchanged route.
	payload, err := json.Marshal(protocol.SessionUpdateEvent{Model: "active-elsewhere", Provider: "p0"})
	if err != nil {
		t.Fatal(err)
	}
	if handled, _ := m.applyClientLifecycle("session.model.updated", payload); !handled {
		t.Fatal("session.model.updated was not handled")
	}
	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.RecentModels) != config.MaxRecentModels || reloaded.RecentModels[0] != (config.RecentModel{Model: "m1", Provider: "p1"}) || reloaded.RecentModels[4] != (config.RecentModel{Model: "m5", Provider: "p5"}) {
		t.Fatalf("same-route reload altered recent models: %+v", reloaded.RecentModels)
	}
}

func TestModelSwitchPreservesNewerPreferencesFromAnotherSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WHIPCODE_HOME", home)
	stale, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	stale.Theme = "dark"

	// Another session updates theme and recent models on disk.
	other, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	other.Theme = "light"
	other.RecentModels = []config.RecentModel{{Model: "other-model", Provider: "b"}}
	if err := other.SavePreferences(); err != nil {
		t.Fatal(err)
	}

	m := &model{
		cfg:       stale,
		modelName: "alpha",
		provName:  "a",
	}
	payload, err := json.Marshal(protocol.SessionUpdateEvent{Model: "zeta", Provider: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if handled, _ := m.applyClientLifecycle("session.model.updated", payload); !handled {
		t.Fatal("session.model.updated was not handled")
	}
	reloaded, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Theme != "light" {
		t.Fatalf("newer theme from another session was overwritten: got %q", reloaded.Theme)
	}
	if len(reloaded.RecentModels) != 3 ||
		reloaded.RecentModels[0] != (config.RecentModel{Model: "zeta", Provider: "b"}) ||
		reloaded.RecentModels[1] != (config.RecentModel{Model: "alpha", Provider: "a"}) ||
		reloaded.RecentModels[2] != (config.RecentModel{Model: "other-model", Provider: "b"}) {
		t.Fatalf("merged recent models = %+v", reloaded.RecentModels)
	}
}
