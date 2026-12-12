package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestClientPreferencesCannotOverwriteFreshHostCredentials(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WHIPCODE_HOME", home)
	stale, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	_, revision, err := UpdateVersioned("", func(c *Config) error { c.UpsertOpenRouter("new-host-secret", false); return nil })
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	stale.Theme = "light"
	if err := stale.SavePreferences(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("client preference save changed runtime configuration")
	}
	current, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if current.Theme != "light" || current.Providers["openrouter"].APIKey != "new-host-secret" {
		t.Fatal("preferences or host credentials were lost")
	}
	_, next, err := ReadVersioned()
	if err != nil {
		t.Fatal(err)
	}
	if revision != next {
		t.Fatal("client preference changed runtime revision")
	}
	preferences, err := os.ReadFile(filepath.Join(home, ClientPreferencesFile))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(preferences, []byte("secret")) {
		t.Fatal("credentials leaked into client preferences")
	}
}

func TestRecordRecentModelAndPreferencesRoundTrip(t *testing.T) {
	var nilCfg *Config
	if nilCfg.RecordRecentModel("alpha", "a") {
		t.Fatal("nil config should not record")
	}

	home := t.TempDir()
	t.Setenv("WHIPCODE_HOME", home)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RecordRecentModel("", "a") || cfg.RecordRecentModel("alpha", "  ") {
		t.Fatal("blank model or provider should be ignored")
	}
	for _, route := range []RecentModel{
		{Model: "m1", Provider: "p1"},
		{Model: "m2", Provider: "p2"},
		{Model: "m3", Provider: "p1"},
		{Model: "m4", Provider: "p2"},
		{Model: "m5", Provider: "p1"},
		{Model: "m6", Provider: "p2"},
	} {
		if !cfg.RecordRecentModel(route.Model, route.Provider) {
			t.Fatalf("expected %+v to change recent models", route)
		}
	}
	if len(cfg.RecentModels) != MaxRecentModels || cfg.RecentModels[0] != (RecentModel{Model: "m6", Provider: "p2"}) || cfg.RecentModels[MaxRecentModels-1] != (RecentModel{Model: "m2", Provider: "p2"}) {
		t.Fatalf("capped recent models = %+v", cfg.RecentModels)
	}
	// Promoting an existing entry moves it to front without duplicating.
	if !cfg.RecordRecentModel(" m3 ", " p1 ") {
		t.Fatal("expected promoting m3@p1 to change order")
	}
	if cfg.RecentModels[0] != (RecentModel{Model: "m3", Provider: "p1"}) || len(cfg.RecentModels) != MaxRecentModels {
		t.Fatalf("promoted recent models = %+v", cfg.RecentModels)
	}
	// Recording the current head again is a no-op.
	if cfg.RecordRecentModel("m3", "p1") {
		t.Fatal("re-recording head route should be a no-op")
	}

	before, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.SavePreferences(); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) || bytes.Contains(after, []byte("recent_models")) {
		t.Fatal("SavePreferences modified config.json or leaked recent_models into it")
	}
	reloaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.RecentModels) != MaxRecentModels || reloaded.RecentModels[0] != (RecentModel{Model: "m3", Provider: "p1"}) {
		t.Fatalf("reloaded recent models = %+v", reloaded.RecentModels)
	}

	// Normalization drops invalid/duplicate entries on load.
	raw := []byte(`{"recent_models":[{"model":" ","provider":"p1"},{"model":"a","provider":""},{"model":"b","provider":"p2"},{"model":"b","provider":"p2"}]}`)
	if err := os.WriteFile(filepath.Join(home, ClientPreferencesFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sanitized, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(sanitized.RecentModels) != 1 || sanitized.RecentModels[0] != (RecentModel{Model: "b", Provider: "p2"}) {
		t.Fatalf("sanitized recent models = %+v", sanitized.RecentModels)
	}

	// Empty and all-invalid recent_models normalize cleanly to nil.
	if got := normalizeRecentModels(nil); got != nil {
		t.Fatalf("expected nil for empty entries, got %+v", got)
	}
	if got := normalizeRecentModels([]RecentModel{{Model: "", Provider: "p1"}, {Model: "m", Provider: " "}}); got != nil {
		t.Fatalf("expected nil for all-invalid entries, got %+v", got)
	}
}
