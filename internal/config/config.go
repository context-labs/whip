// Package config loads and saves whip's JSONC configuration from ~/.whipcode.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/context-labs/whip/internal/buildinfo"
	"github.com/context-labs/whip/internal/openaiauth"
)

// API flavor constants. The zero value and APICompletions mean the generic
// OpenAI-compatible chat-completions wire protocol; APICodex is the fixed
// ChatGPT subscription endpoint (openaiauth.Provider); APIMessages speaks
// Anthropic Messages natively (internal/llm/messages.go).
const (
	APICompletions = "openai-completions"
	APICodex       = openaiauth.Provider
	APIMessages    = "anthropic-messages"
)

// KnownAPI reports whether s names a supported provider API flavor. The empty
// string is valid: it means APICompletions (the historical default).
func KnownAPI(s string) bool {
	switch s {
	case "", APICompletions, APICodex, APIMessages:
		return true
	}
	return false
}

// GenericChatAPI reports whether s is the generic chat-completions wire
// contract (open to custom endpoints and setup forms). Codex and Messages are
// fixed-protocol providers, not generic endpoints.
func GenericChatAPI(s string) bool {
	return s == "" || s == APICompletions
}

// Provider is an API endpoint that can serve models.
type Provider struct {
	Name      string `json:"name,omitempty"`
	BaseURL   string `json:"baseUrl"`
	API       string `json:"api"`              // flavor constant, see api.go
	APIKey    string `json:"apiKey,omitempty"` // literal key or a secret reference ("$VAR"/"${VAR}"/"!cmd"); apiKeyEnv is another option
	APIKeyEnv string `json:"apiKeyEnv,omitempty"`
	Auth      string `json:"auth,omitempty"` // "none" explicitly disables authentication; omitted resolves a key
}

// Key returns the resolved API key for the provider, "" when none is
// configured. Unresolvable secret references degrade to "" like a missing
// key; ResolveKey reports the error for callers that can surface it.
func (p Provider) Key(cfg ...*Config) string {
	k, _ := p.ResolveKey(cfg...)
	return k
}

// ResolveKey is Key with error detail: apiKey/apiKeyEnv may hold a secret
// reference (see ResolveSecret), resolved here at the point of use so the
// config file and session store hold only references and a missing var only
// errors when the provider is actually used. The resolved value never enters
// the event log.
func (p Provider) ResolveKey(cfg ...*Config) (string, error) {
	key, _, err := p.resolveKeyWithCredentials(true, DiscoverCredentials(providerCredentialConfigs(p, cfg)...))
	return key, err
}

// whipInferenceNetKey reads the machine key from ~/.whipcode/inference-net.json
// (written by `whipcode auth inference-net login`).
func whipInferenceNetKey() string {
	dir, err := Dir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, "inference-net.json"))
	if err != nil {
		return ""
	}
	var a struct {
		MachineKey string `json:"machineKey"`
	}
	if json.Unmarshal(data, &a) != nil {
		return ""
	}
	return a.MachineKey
}

// infKey reads apiKey/codingAgentApiKey from ~/.inf/config.json (written by `inf auth set-key`).
func infKey() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".inf", "config.json"))
	if err != nil {
		return ""
	}
	var c struct {
		APIKey            string `json:"apiKey"`
		CodingAgentAPIKey string `json:"codingAgentApiKey"`
	}
	if json.Unmarshal(data, &c) != nil {
		return ""
	}
	if c.APIKey != "" {
		return c.APIKey
	}
	return c.CodingAgentAPIKey
}

// Model routes a model to one or more providers that serve it.
type Model struct {
	Name      string   `json:"name,omitempty"`
	Providers []string `json:"providers"`    // provider keys, first is the default
	ID        string   `json:"id,omitempty"` // model id sent to the API; defaults to the map key
	// Context is the model's context window (max INPUT tokens). The provider's
	// /models context_length overrides it when advertised; this is the fallback
	// and the value shown for providers that don't report one.
	Context int `json:"context,omitempty"`
	// MaxOut caps OUTPUT tokens (the max_tokens request param). 0 uses the
	// provider's max_completion_tokens when advertised, else the resolved context window.
	MaxOut int `json:"maxOut,omitempty"`
	// MaxTokens is the legacy field name for Context (it was misnamed: it held
	// the context window, not an output cap). Read on load for back-compat.
	MaxTokens int `json:"maxTokens,omitempty"`
	// Vision reports whether the model accepts image inputs. When false (the
	// default), @image tags are NOT inlined as base64 vision parts — the model
	// gets a pointer note instead, so a text-only model isn't sent a request it
	// would reject. A provider-advertised input_modalities entry overrides this.
	Vision bool `json:"vision,omitempty"`
	// SamplingParams are optional per-model sampling knobs (temperature, top_p)
	// applied to outbound chat-completion requests for this model. Fields are
	// omitted from requests when unset, so provider defaults are preserved.
	SamplingParams *SamplingParams `json:"samplingParams,omitempty"`
}

// SamplingParams holds optional per-model sampling knobs sent on outbound
// chat-completion requests. Pointer fields: a 0.0 temperature/top_p is a
// legitimate value, and nil means "don't send" (provider default).
type SamplingParams struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
}

// ContextWindow returns the model's context (input) size, honoring the legacy
// maxTokens field for configs written before the rename.
func (m Model) ContextWindow() int {
	if m.Context > 0 {
		return m.Context
	}
	return m.MaxTokens
}

// DefaultCompactPct is the built-in compaction threshold: compact once the
// estimated context use crosses this percent of the model's context window.
// 50% keeps compaction deterministic instead of letting the context bloat.
const DefaultCompactPct = 50

// Config is the root of ~/.whipcode/config.json (JSONC: comments allowed).
type Config struct {
	RemoteHosts           []RemoteHost        `json:"remote_hosts,omitempty"`
	DefaultPermissionMode string              `json:"defaultPermissionMode,omitempty"` // permission mode for new sessions; empty defaults to prompt
	DefaultModel          string              `json:"defaultModel"`
	DefaultProvider       string              `json:"defaultProvider,omitempty"` // override the model's first provider
	DefaultEffort         string              `json:"defaultEffort,omitempty"`   // reasoning effort for new sessions: "" defaults to "low"; "off", "low", "medium", "high"
	CompactModel          string              `json:"compactModel,omitempty"`    // model for compaction summaries; "" = each conversation's own model and provider
	CompactProvider       string              `json:"compactProvider,omitempty"` // custom model provider; ignored when CompactModel is empty
	CompactPct            int                 `json:"compactPct,omitempty"`      // compact at this % of the context window; 0 = DefaultCompactPct
	Theme                 string              `json:"theme,omitempty"`           // "light", "dark", a user theme name (themes/<name>.json under the config dir), or "" (auto-detect at startup)
	Sidebar               *bool               `json:"sidebar,omitempty"`         // the left column of panels; nil = shown when the terminal is ≥120 cols, false = hidden at startup (ctrl+x b still toggles)
	Repl                  *bool               `json:"repl,omitempty"`            // true opens the REPL panel at startup (ctrl+x r still toggles)
	Panel                 string              `json:"panel,omitempty"`           // the expanded left panel at startup: agents (default), context or lsp (ctrl+x 1/2/3 still switch)
	Mouse                 *bool               `json:"mouse,omitempty"`           // false disables capture so native terminal selection works
	Thinking              *bool               `json:"thinking,omitempty"`        // nil defaults to on; false hides reasoning tokens (ctrl+o)
	CollapsePaste         *bool               `json:"collapsePaste,omitempty"`   // nil/false: pastes land verbatim; true collapses ≥3-line pastes into a [Pasted ~N lines] placeholder
	RecentModels          []RecentModel       `json:"-"`                         // client MRU model routes persisted only in client-preferences.json
	GoalMaxRounds         int                 `json:"goalMaxRounds,omitempty"`   // global goal-loop round cap; 0 = DefaultGoalMaxRounds; projects.json may override per folder
	RLM                   RLMConfig           `json:"rlm,omitzero"`
	MaxRetries            int                 `json:"maxRetries,omitempty"` // attempts per provider request on transient failures (429/5xx/network/stall) before the first delta; 0 = llm.DefaultMaxAttempts, 1 = no retries. A stream that fails after its first delta is regenerated at most llm.DefaultRegenerations times regardless.
	Providers             map[string]Provider `json:"providers"`
	ProviderKeySources    ProviderKeySources  `json:"providerKeySources,omitzero"`
	DisabledProviders     []string            `json:"disabledProviders,omitempty"`
	Models                map[string]Model    `json:"models"`
	// MCPServers is whip's own MCP server block (whip-native shape; see
	// internal/mcp.ServerConfig for the normalized semantics). On load it is
	// merged over imported claude/codex configs: whipcode always wins per name.
	MCPServers map[string]MCPServer `json:"mcp,omitempty"`
	// MCPImport gates which imported MCP server definitions whipcode picks up
	// (claude-style .mcp.json, codex-style ~/.codex/config.toml). nil imports
	// both sources, preserving the pre-gating behavior.
	MCPImport *MCPImport `json:"mcpImport,omitempty"`
	// BrandIcons lets the import screen ask DuckDuckGo's icon endpoint for the
	// logo of an MCP server the app has no bundled mark for, by registrable
	// domain. nil is on; false keeps every lookup on this machine.
	BrandIcons *bool `json:"brandIcons,omitempty"`
	// LSPServers is whip's own LSP server block (whip-native shape; see
	// internal/lsp.FromConfigMap for the merge semantics). Entries extend or
	// disable the built-in registry (gopls).
	LSPServers map[string]LSPServer `json:"lsp,omitempty"`
	// Browser configures the native browser subsystem (internal/browser).
	Browser BrowserConfig `json:"browser,omitzero"`
	// Computer configures computer-use (internal/computer): which apps
	// computer_exec may drive.
	Computer ComputerConfig `json:"computer,omitzero"`
	// Permissions is the global "always allow" list consulted before a
	// permission prompt.
	Permissions PermissionsConfig `json:"permissions,omitzero"`
}

// PermissionsConfig entries are "operation:rule", e.g. "bash:go test" — the
// rule is the arity-collapsed command prefix or the canonical path.
type PermissionsConfig struct {
	Allow []string `json:"allow,omitempty"`
}

// RLMConfig controls the disposable Starlark worker. Zero limit values use
// the runtime defaults documented by the RLM contract.
type RLMConfig struct {
	MaxConcurrentHostCalls int    `json:"maxConcurrentHostCalls,omitempty"`
	DefaultEngine          string `json:"defaultEngine,omitempty"`
	Steps                  uint64 `json:"steps,omitempty"`
	HostRequests           int    `json:"hostRequests,omitempty"`
	WallMillis             int    `json:"wallMillis,omitempty"`
	MemoryMiB              int    `json:"memoryMiB,omitempty"`
	OutputBytes            int    `json:"outputBytes,omitempty"`
	FrameBytes             int    `json:"frameBytes,omitempty"`
	MaxWorkers             int    `json:"maxWorkers,omitempty"`
}

// ComputerConfig gates computer_exec per app (codex's per-bundle-id model).
type ComputerConfig struct {
	// Allow lists app names/bundle ids approved without prompting
	// (e.g. ["Google Chrome", "com.google.Chrome"]).
	Allow []string `json:"allow,omitempty"`
	// Deny lists apps never drivable (wins over allow).
	Deny []string `json:"deny,omitempty"`
	// DefaultDeny, when true, gates unlisted apps behind approval. Default
	// is false — allow-all, and users build blocklists via `deny` (or
	// /computer-use deny <app> in-session).
	DefaultDeny *bool `json:"defaultDeny,omitempty"`
	// Enabled false hides computer_exec entirely.
	Enabled *bool `json:"enabled,omitempty"`
}

// BrowserConfig controls browser_exec: which Chrome to drive and the
// private-address policy for non-live backends.
type BrowserConfig struct {
	// Mode: "live" (attach to the user's running Chrome, default),
	// "dedicated" (whip-owned profile), "headless", or "extension" (drive
	// the user's real logged-in tab through the whipcode extension — the only
	// way onto the default profile on Chrome ≥ 136).
	Mode string `json:"mode,omitempty"`
	// Driver selects the implementation used by browser sessions. Empty uses
	// the built-in default (rod); supported values are "rod" and "chromedp".
	Driver string `json:"driver,omitempty"`
	// CDPURL attaches live mode to an explicit DevTools endpoint instead of
	// the profile scan (http:// or ws://).
	CDPURL string `json:"cdpUrl,omitempty"`
	// AllowPrivateURLs permits private/LAN targets on dedicated/headless
	// backends (default false; live mode is always exempt — the user's own
	// browser on their own network).
	AllowPrivateURLs bool `json:"allowPrivateUrls,omitempty"`
	// Enabled false hides the browser_exec tool entirely.
	Enabled *bool `json:"enabled,omitempty"`
}

// LSPServer is the config-file form of an LSP server entry. It mirrors
// MCPServer minus the remote fields (LSP is stdio-only here).
type LSPServer struct {
	Command     []string          `json:"command,omitempty"`
	Extensions  []string          `json:"extensions,omitempty"`
	RootMarkers []string          `json:"rootMarkers,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Enabled     *bool             `json:"enabled,omitempty"`
}

// MCPImport selects which imported MCP server definitions whipcode picks up.
// Three sources: claude (the user's ~/.claude.json), codex (the user's
// ~/.codex/config.toml) and project (the repository's .mcp.json in the
// session cwd). A nil claude or codex entry (or nil Enabled) leaves that
// source on: they are the user's own files. project is off unless enabled,
// because a repository author wrote it and enabling it runs those programs
// at session start. Example:
//
//	"mcpImport": {
//	  "codex": { "enabled": true, "exclude": ["node_repl"] },
//	  "project": { "enabled": true }
//	}
type MCPImport struct {
	Claude  *MCPImportSource `json:"claude,omitempty"`
	Codex   *MCPImportSource `json:"codex,omitempty"`
	Project *MCPImportSource `json:"project,omitempty"`
	// Opencode is the user's ~/.config/opencode files; on unless disabled,
	// like the other user-owned sources.
	Opencode *MCPImportSource `json:"opencode,omitempty"`
	// Offered records that the import screen was shown on this host and
	// answered (imported or skipped); the app does not offer again by itself.
	Offered bool `json:"offered,omitempty"`
}

// MCPImportSource gates one import source. Enabled nil means on; Only, when
// non-empty, is an allowlist of server names; Exclude is a denylist and wins
// over Only when both are set (documented behavior, no validation error).
type MCPImportSource struct {
	Enabled *bool    `json:"enabled,omitempty"`
	Only    []string `json:"only,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// MCPServer is the config-file form of an MCP server entry. It mirrors
// mcp.ServerConfig without importing that package (config is a leaf).
type MCPServer struct {
	Origin         string            `json:"origin,omitempty"`
	Source         string            `json:"source,omitempty"`
	Command        []string          `json:"command,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	URL            string            `json:"url,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	Enabled        *bool             `json:"enabled,omitempty"`
	Note           string            `json:"note,omitempty"`
	StartupTimeout int               `json:"startupTimeout,omitempty"`
	ToolTimeout    int               `json:"toolTimeout,omitempty"`
}

// Dir returns the whipcode home directory (~/.whipcode), creating it if needed.
// WHIPCODE_HOME overrides the location — used by tests to keep fixture writes
// far away from the real config.
func Dir() (string, error) {
	if d := os.Getenv(buildinfo.Env("HOME")); d != "" {
		return d, os.MkdirAll(d, 0o700) //nolint:gosec // G703: WHIPCODE_HOME is the user's own env override for the config dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := buildinfo.Home(home)
	return dir, os.MkdirAll(dir, 0o700)
}

// Path is the config file location (~/.whipcode/config.json, or under WHIPCODE_HOME),
// for surfaces that tell the person where a write went.
func Path() (string, error) { return path() }

func path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// fingerprint summarizes a config for the operation log: enough to spot a
// clobbering write (providers/models collapsing, fixture values appearing)
// without logging secrets.
func (c *Config) fingerprint() string {
	return fmt.Sprintf("providers=%d models=%d default=%q compact=%q",
		len(c.Providers), len(c.Models), c.DefaultModel, c.CompactModel)
}

// Load reads ~/.whipcode/config.json, writing a default config on first run. The
// file is JSONC: comments and trailing commas are allowed.
func Load() (*Config, error) {
	configurationMu.Lock()
	defer configurationMu.Unlock()
	c, err := loadUnlocked()
	if err != nil {
		return nil, err
	}
	// Invalid client preferences must not prevent the execution daemon starting.
	if err := loadClientPreferences(c); err != nil {
		logf("config.preferences", "could not load client preferences: %v", err)
	}
	return c, nil
}

func loadUnlocked() (*Config, error) {
	p, err := path()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		cfg := Default()
		logf("config.load", "missing file, writing defaults (%s)", cfg.fingerprint())
		return cfg, cfg.saveUnlocked()
	}
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := ParseJSONC(data, &cfg); err != nil {
		logf("config.load", "PARSE FAILURE %s: %v (%d bytes)", p, err, len(data))
		return nil, fmt.Errorf("parse %s: %w", p, err)
	}
	if err := cfg.RLM.Validate(); err != nil {
		return nil, err
	}
	// Recover from a clobbered/empty config: no providers and no models is
	// never a usable state, so prefer the backup, else regenerate defaults —
	// BUT preserve any MCP server/import entries: an mcp-only config is valid
	// (the user may configure servers before providers), and regenerating
	// defaults would silently wipe them.
	if len(cfg.Providers) == 0 && len(cfg.Models) == 0 {
		logf("config.load", "CLOBBERED/EMPTY config detected (%d bytes on disk), attempting recovery", len(data))
		if bak, err := os.ReadFile(p + ".bak"); err == nil {
			var restored Config
			if ParseJSONC(bak, &restored) == nil && (len(restored.Providers) > 0 || len(restored.Models) > 0) {
				logf("config.load", "restored from .bak (%s)", restored.fingerprint())
				if len(restored.MCPServers) == 0 && len(cfg.MCPServers) > 0 {
					restored.MCPServers = cfg.MCPServers // keep the user's servers
				}
				if restored.MCPImport == nil {
					restored.MCPImport = cfg.MCPImport // keep import gating too
				}
				if !cfg.ProviderKeySources.IsZero() {
					restored.ProviderKeySources = cfg.ProviderKeySources
				}
				if cfg.DisabledProviders != nil {
					restored.DisabledProviders = slices.Clone(cfg.DisabledProviders)
				}
				if cfg.RLM != (RLMConfig{}) {
					restored.RLM = cfg.RLM
				}
				return &restored, restored.saveUnlocked()
			}
		}
		def := Default()
		def.MCPServers = cfg.MCPServers // mcp-only configs are valid; keep them
		def.MCPImport = cfg.MCPImport
		def.ProviderKeySources = cfg.ProviderKeySources
		def.DisabledProviders = slices.Clone(cfg.DisabledProviders)
		def.RLM = cfg.RLM
		logf("config.load", "no usable .bak; regenerated defaults (%s), keeping %d mcp entries", def.fingerprint(), len(cfg.MCPServers))
		return def, def.saveUnlocked()
	}
	logf("config.load", "ok (%s)", cfg.fingerprint())
	return &cfg, nil
}

// Save writes the config back to ~/.whipcode/config.json. The write is atomic
// (temp file + rename) and the previous contents are kept in config.json.bak.
// As a safety net, Save refuses to overwrite an existing healthy config (one
// with providers/models) with a structurally empty one — that path has only
// ever been reached by a bug, never intentionally.
func (c *Config) Save() error {
	configurationMu.Lock()
	defer configurationMu.Unlock()
	return c.saveUnlocked()
}

func (c *Config) saveUnlocked() error {
	if err := c.RLM.Validate(); err != nil {
		return err
	}
	p, err := path()
	if err != nil {
		return err
	}
	if len(c.Providers) == 0 && len(c.Models) == 0 {
		if existing, err := os.ReadFile(p); err == nil {
			var cur Config
			if ParseJSONC(existing, &cur) == nil && (len(cur.Providers) > 0 || len(cur.Models) > 0) {
				logf("config.save", "REFUSED empty overwrite of healthy config (disk had providers=%d models=%d)", len(cur.Providers), len(cur.Models))
				return fmt.Errorf("refusing to overwrite %s: existing config has providers/models but the value being saved is empty", p)
			}
		}
	}
	data, err := marshalConfig(c)
	if err != nil {
		return err
	}
	// log the before/after fingerprint so a bad write is attributable
	if existing, err := os.ReadFile(p); err == nil && len(existing) > 0 {
		var cur Config
		if ParseJSONC(existing, &cur) == nil {
			logf("config.save", "before=(%s) after=(%s)", cur.fingerprint(), c.fingerprint())
		} else {
			logf("config.save", "before=(unparseable, %d bytes) after=(%s)", len(existing), c.fingerprint())
		}
		// best-effort backup before replacing
		_ = os.WriteFile(p+".bak", existing, 0o600) //nolint:gosec // G703: p is the whip-owned config path
	} else {
		logf("config.save", "first write (%s)", c.fingerprint())
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		logf("config.save", "write tmp failed: %v", err)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		logf("config.save", "rename failed: %v", err)
		return err
	}
	return nil
}

// marshalConfig renders the config as JSONC with a header comment.
func marshalConfig(c *Config) ([]byte, error) {
	body, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return nil, err
	}
	header := "// whipcode configuration — JSONC: comments and trailing commas are allowed.\n" +
		"// providers: declare each API endpoint once. models: route each model to one or\n" +
		"// more providers (first is the default). defaultModel/defaultProvider pick the route.\n" +
		"// mcp: whip's own MCP servers; mcpImport: gate claude/codex/project imports, e.g.\n" +
		"//   \"mcpImport\": { \"codex\": { \"enabled\": true, \"exclude\": [\"node_repl\"] } }\n"
	out := append([]byte(header), body...)
	return append(out, '\n'), nil
}

// Resolve picks the provider and API model id for a model name.
// provider may be "" to use the config default routing.
func (c *Config) Resolve(model, provider string) (Provider, Model, string, error) {
	_, resolvedProvider, resolvedModel, apiID, err := c.ResolveRoute(model, provider)
	return resolvedProvider, resolvedModel, apiID, err
}

// ResolveRoute also returns the selected provider's configuration key. Callers
// use that identity to look up the catalog for the endpoint actually selected,
// including when a catalog-only model overrides default routing. An omitted
// model selects the saved default model/provider pair together.
func (c *Config) ResolveRoute(model, provider string) (string, Provider, Model, string, error) {
	if model == "" {
		model = c.DefaultModel
		if provider == "" {
			provider = c.DefaultProvider
		}
	}
	m, ok := c.Models[model]
	if !ok {
		// Catalog fallback: a provider-advertised model needs no config entry;
		// config entries stay authoritative overrides when present.
		var err error
		m, provider, err = c.resolveFromCatalog(model, provider)
		if err != nil {
			return "", Provider{}, Model{}, "", err
		}
	}
	if provider == "" {
		provider = c.DefaultProvider
	}
	if provider == "" && len(m.Providers) > 0 {
		provider = m.Providers[0]
	}
	providers := c.EffectiveProviders()
	p, ok := providers[provider]
	if !ok {
		return "", Provider{}, Model{}, "", fmt.Errorf("provider %q is unavailable (providers: %s)", provider, keys(providers))
	}
	id := m.ID
	if id == "" {
		id = model
	}
	return provider, p, m, id, nil
}

// UnknownModelError flags a Resolve miss the caller may recover from by
// refreshing the provider catalogs and retrying: the model is absent from
// both cfg.Models and every provider's cached /models list, which a stale
// (or deleted) ~/.whipcode/models.json causes even for live models.
type UnknownModelError struct {
	Model string
	known string // config model names, for the message
}

func (e *UnknownModelError) Error() string {
	return fmt.Sprintf("unknown model %q (models: %s)", e.Model, e.known)
}

// resolveFromCatalog synthesizes a Model for an id advertised in a provider's
// cached /models catalog but absent from cfg.Models. Capabilities (context,
// max output, vision) come from the catalog entry; the provider routing is the
// catalog's owner. provider may pin the choice ("" scans all providers); when
// several providers advertise the id and none is pinned, it errors naming the
// candidates so the user can disambiguate with -p / a provider argument.
func (c *Config) resolveFromCatalog(model, provider string) (Model, string, error) {
	type hit struct {
		prov string
		mi   *ModelInfoLite
	}
	var hits []hit
	providers := c.EffectiveProviders()
	for name, cat := range LoadCatalogs() {
		if provider != "" && name != provider {
			continue
		}
		if route, ok := providers[name]; !ok || strings.TrimRight(route.BaseURL, "/") != strings.TrimRight(cat.BaseURL, "/") {
			continue // catalog for a provider no longer configured
		}
		cat = EnrichPresetCatalog(name, providers[name], cat)
		if mi := cat.Find(model); mi != nil {
			hits = append(hits, hit{name, mi})
		}
	}
	if len(hits) == 0 {
		return Model{}, "", &UnknownModelError{Model: model, known: keys(c.Models)}
	}
	if len(hits) > 1 {
		names := make([]string, len(hits))
		for i, h := range hits {
			names[i] = h.prov
		}
		return Model{}, "", fmt.Errorf("model %q is advertised by multiple providers (%s); pass a provider to disambiguate (-p / /model %s <provider>)",
			model, strings.Join(names, ", "), model)
	}
	h := hits[0]
	m := Model{
		Providers: []string{h.prov},
		ID:        model,
		Context:   h.mi.ContextLength,
		MaxOut:    h.mi.MaxCompletionTokens,
	}
	if slices.Contains(h.mi.InputModalities, "image") {
		m.Vision = true
	}
	return m, h.prov, nil
}

// Snapshot returns an immutable copy suitable for model-resolution closures.
// Maps are copied one level deep —
// their struct values are plain data; nested slices are never mutated in
// place, only replaced wholesale with the map entry.
func (c *Config) Snapshot() *Config {
	snap := *c
	snap.DisabledProviders = slices.Clone(c.DisabledProviders)
	snap.ProviderKeySources = c.ProviderKeySources.clone()
	snap.Providers = make(map[string]Provider, len(c.Providers))
	maps.Copy(snap.Providers, c.Providers)
	snap.Models = make(map[string]Model, len(c.Models))
	maps.Copy(snap.Models, c.Models)
	return &snap
}

func keys[V any](m map[string]V) string {
	s := ""
	for k := range m {
		if s != "" {
			s += ", "
		}
		s += k
	}
	return s
}

// Default returns the first-run config, wired for inference.net.
func Default() *Config {
	return &Config{
		DefaultModel: "kimi-k3-fast",
		MCPImport: &MCPImport{
			Claude: &MCPImportSource{Enabled: new(false)},
			Codex:  &MCPImportSource{Enabled: new(false)},
		},
		//nolint:gosec // G101: APIKeyEnv holds env var NAMES, not credentials
		Providers: map[string]Provider{
			"inference-net": {
				Name:      "Inference.net",
				BaseURL:   "https://api.inference.net/v1",
				API:       "openai-completions",
				APIKeyEnv: "INFERENCE_API_KEY",
			},
		},
		Models: map[string]Model{
			"kimi-k3":                {Providers: []string{"inference-net"}, Context: 1048576, Vision: true},
			"kimi-k3-fast":           {Providers: []string{"inference-net"}, Context: 1048576, Vision: true},
			"glm-5.2-fast":           {Providers: []string{"inference-net"}, Context: 128000},
			"deepseek-v4-flash-0731": {Providers: []string{"inference-net"}, Context: 384000},
		},
	}
}

// Engine is the language used by fresh sessions when no selector is supplied.
func (c RLMConfig) Engine() string {
	if c.DefaultEngine == "" {
		return "starlark"
	}
	return c.DefaultEngine
}

// Validate rejects invalid engine or concurrency preferences at configuration I/O.
func (c RLMConfig) Validate() error {
	if c.Engine() != "starlark" && c.Engine() != "quickjs" {
		return fmt.Errorf("unknown rlm.defaultEngine %q", c.DefaultEngine)
	}
	if c.MaxConcurrentHostCalls < 0 || c.MaxConcurrentHostCalls > 16 {
		return errors.New("rlm.maxConcurrentHostCalls must be 1..16, or 0 for the default")
	}
	return nil
}
