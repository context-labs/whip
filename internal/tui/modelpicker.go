package tui

import (
	"fmt"
	"sort"
	"strings"

	"github.com/context-labs/whip/internal/protocol"

	tea "charm.land/bubbletea/v2"

	"github.com/context-labs/whip/internal/config"
)

// modelItem is one selectable model@provider route.
type modelItem struct {
	model    string
	provider string
	url      string
	// fromCatalog marks routes advertised by the provider's /models catalog
	// rather than configured in ~/.whipcode/config.json — rendered dim with a
	// (new) marker.
	fromCatalog bool
	// recent marks routes promoted into the top "Recent" group in the model picker.
	recent bool
}

// modelFilter is the shared type-to-filter for every model-selecting surface
// (/model picker routes, palette model panels): a query plus the row indexes
// it matches. Matches are tiered fuzzy (substring of the model or provider,
// then subsequence), ranked best-first via matchTier. An empty query matches
// everything (match == nil); a non-empty query with no hits yields an empty
// (non-nil) match so views can render "no models match".
type modelFilter struct {
	query string
	match []int // indexes into the caller's list, in ranked order; nil = no query
}

// apply refilters the rows with the given scoring function; empty query
// restores the full list. score returns the match tier for row i (lower is
// better, negative = no match).
func (f *modelFilter) apply(rows int, score func(i int) int) {
	q := strings.ToLower(strings.TrimSpace(f.query))
	if q == "" {
		f.match = nil
		return
	}
	type hit struct {
		i, tier int
	}
	var hits []hit
	for i := range rows {
		if tier := score(i); tier >= 0 {
			hits = append(hits, hit{i, tier})
		}
	}
	sort.SliceStable(hits, func(a, b int) bool { return hits[a].tier < hits[b].tier })
	f.match = make([]int, 0, len(hits))
	for _, h := range hits {
		f.match = append(f.match, h.i)
	}
}

// view returns the indexes into rows the filter currently shows (all rows in
// order when the query is empty).
func (f *modelFilter) view(rows int) []int {
	if f.match == nil {
		idx := make([]int, rows)
		for i := range idx {
			idx[i] = i
		}
		return idx
	}
	return f.match
}

// typeRunes appends typed runes to the query; backspace trims one. Both
// return whether the query changed (so callers re-apply).
func (f *modelFilter) typeRunes(rs []rune) bool {
	if len(rs) == 0 {
		return false
	}
	f.query += string(rs)
	return true
}

func (f *modelFilter) backspace() bool {
	if f.query == "" {
		return false
	}
	f.query = f.query[:len(f.query)-1]
	return true
}

// modelPicker is the /model browser: models grouped, providers indented under them.
type modelPicker struct {
	items      []modelItem
	filter     modelFilter // type-to-filter over items
	idx        int
	staleHints []string // providers whose cached catalog is past its TTL
	// sessionOnly marks a picker opened by /model-for-session: the selection
	// switches the model without persisting it as the new default.
	sessionOnly bool
}

// view returns the items the picker is currently showing.
func (p *modelPicker) view() []modelItem {
	idx := p.filter.view(len(p.items))
	out := make([]modelItem, len(idx))
	for i, j := range idx {
		out[i] = p.items[j]
	}
	return out
}

// applyQuery refilters items; empty query restores the full list.
func (p *modelPicker) applyQuery() {
	q := strings.ToLower(strings.TrimSpace(p.filter.query))
	p.filter.apply(len(p.items), func(i int) int {
		it := p.items[i]
		return bestTier(it.model, it.provider, q)
	})
}

// bestTier is the best (lowest non-negative) match tier of the model and
// provider names against query q; -1 if neither matches.
func bestTier(model, provider, q string) int {
	tm, tp := matchTier(model, q), matchTier(provider, q)
	switch {
	case tm >= 0 && tp >= 0:
		return min(tm, tp)
	case tm >= 0:
		return tm
	default:
		return tp
	}
}

// resolveModelFuzzy fuzzy-matches name against the known model routes (config +
// catalog). Exact names pass through untouched. A single best-tier hit wins;
// several equally-good distinct models report false with the candidates named.
func resolveModelFuzzy(cfg *config.Config, name string, catalogs map[string]config.Catalog) (string, bool, []string) {
	if _, ok := cfg.Models[name]; ok {
		return name, true, nil
	}
	for p := range cfg.Providers {
		if cat, ok := catalogs[p]; ok && cat.Find(name) != nil {
			return name, true, nil // exact catalog id
		}
	}
	q := strings.ToLower(name)
	type hit struct {
		model string
		tier  int
	}
	var hits []hit
	for _, it := range buildModelItems(cfg, catalogs) {
		if tier := bestTier(it.model, it.provider, q); tier >= 0 {
			hits = append(hits, hit{it.model, tier})
		}
	}
	if len(hits) == 0 {
		return "", false, nil
	}
	best := hits[0].tier
	seen := map[string]bool{}
	var models []string
	for _, h := range hits {
		if h.tier != best || seen[h.model] {
			continue
		}
		seen[h.model] = true
		models = append(models, h.model)
	}
	if len(models) > 1 {
		return "", false, models
	}
	return models[0], true, nil
}

// buildModelItems flattens the config into selectable routes, models sorted
// alphabetically, providers in each model's declared order. Models advertised
// by a provider's cached /models catalog but absent from cfg.Models follow in
// a dim "(new)" section — selecting one resolves through the catalog fallback
// and persists to config only via switchModel.
func buildModelItems(cfg *config.Config, catalogs map[string]config.Catalog) []modelItem {
	if cfg == nil {
		return nil
	}
	names := make([]string, 0, len(cfg.Models))
	for name := range cfg.Models {
		names = append(names, name)
	}
	sort.Strings(names)
	var items []modelItem
	for _, name := range names {
		for _, p := range cfg.Models[name].Providers {
			if prov, ok := cfg.Providers[p]; ok {
				items = append(items, modelItem{model: name, provider: p, url: prov.BaseURL})
			}
		}
	}
	return appendCatalogRoutes(items, cfg, catalogs)
}

// resolveModelCommandArgs turns the convenient `/model <name>` form into an
// explicit model/provider route before it crosses the daemon boundary. That
// keeps session.model deterministic when the current provider does not serve
// the requested model and reports ambiguous catalog routes to the user.
func (m *model) resolveModelCommandArgs(args string) (string, error) {
	fields := strings.Fields(args)
	if len(fields) != 1 || m.cfg == nil {
		return args, nil
	}
	name, ok, ambiguous := resolveModelFuzzy(m.cfg, fields[0], m.catalogs)
	if !ok {
		if len(ambiguous) > 0 {
			return "", fmt.Errorf("model %q is ambiguous: %s", fields[0], strings.Join(ambiguous, ", "))
		}
		return "", fmt.Errorf("unknown model %q", fields[0])
	}
	var routes []modelItem
	for _, item := range buildModelItems(m.cfg, m.catalogs) {
		if item.model == name {
			routes = append(routes, item)
		}
	}
	if len(routes) == 0 {
		return "", fmt.Errorf("model %q has no configured provider", name)
	}
	for _, route := range routes {
		if route.provider == m.provName {
			return name + " " + route.provider, nil
		}
	}
	if len(routes) > 1 {
		providers := make([]string, 0, len(routes))
		for _, route := range routes {
			providers = append(providers, route.provider)
		}
		return "", fmt.Errorf("model %q is available from multiple providers (%s); specify one", name, strings.Join(providers, ", "))
	}
	return name + " " + routes[0].provider, nil
}

// appendCatalogRoutes adds one route per catalog-advertised model that has no
// cfg.Models entry, sorted by model name. Configured models win: a catalog id
// already in cfg.Models adds nothing.
func appendCatalogRoutes(items []modelItem, cfg *config.Config, cats map[string]config.Catalog) []modelItem {
	provs := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		provs = append(provs, name)
	}
	sort.Strings(provs)
	var extra []modelItem
	for _, p := range provs {
		cat, ok := cats[p]
		if !ok {
			continue
		}
		for _, mi := range cat.Models {
			if _, configured := cfg.Models[mi.ID]; configured {
				continue
			}
			extra = append(extra, modelItem{model: mi.ID, provider: p, url: cat.BaseURL, fromCatalog: true})
		}
	}
	sort.Slice(extra, func(a, b int) bool {
		if extra[a].model != extra[b].model {
			return extra[a].model < extra[b].model
		}
		return extra[a].provider < extra[b].provider
	})
	return append(items, extra...)
}

// staleCatalogs names configured providers whose cached catalog is missing or
// past its TTL — the picker's hint that freshly announced models may not show.
func staleCatalogs(cfg *config.Config, cats map[string]config.Catalog) []string {
	var out []string
	for name := range cfg.Providers {
		if cat, ok := cats[name]; !ok || cat.Stale() {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// withRecentModels promotes matching recently used routes to the top of items
// (marked recent=true) in MRU order and removes their duplicate entries from
// the provider groups below. Unmatched or stale recent routes are skipped.
func withRecentModels(items []modelItem, recent []config.RecentModel) []modelItem {
	if len(items) == 0 || len(recent) == 0 {
		return items
	}
	type routeKey struct{ model, provider string }
	index := make(map[routeKey]int, len(items))
	for i, it := range items {
		key := routeKey{model: it.model, provider: it.provider}
		if _, exists := index[key]; !exists {
			index[key] = i
		}
	}
	used := make([]bool, len(items))
	promoted := make([]modelItem, 0, min(len(recent), len(items)))
	for _, r := range recent {
		key := routeKey{model: r.Model, provider: r.Provider}
		i, ok := index[key]
		if !ok || used[i] {
			continue
		}
		used[i] = true
		it := items[i]
		it.recent = true
		promoted = append(promoted, it)
	}
	if len(promoted) == 0 {
		return items
	}
	out := make([]modelItem, 0, len(items))
	out = append(out, promoted...)
	for i, it := range items {
		if !used[i] {
			out = append(out, it)
		}
	}
	return out
}

func (m *model) recordRecentModelSwitch(prevModel, prevProvider, nextModel, nextProvider string) {
	if m.cfg == nil {
		return
	}
	// Reloads and compaction reconfigurations re-emit session.model.updated with
	// the unchanged route; ignore same-route events so they never rewrite MRU order.
	if prevModel == nextModel && prevProvider == nextProvider {
		return
	}
	var routes []config.RecentModel
	if nextModel != "" && nextProvider != "" {
		routes = append(routes, config.RecentModel{Model: nextModel, Provider: nextProvider})
	}
	if prevModel != "" && prevProvider != "" {
		routes = append(routes, config.RecentModel{Model: prevModel, Provider: prevProvider})
	}
	if len(routes) == 0 {
		return
	}
	_ = m.cfg.SaveRecentModels(routes...)
}

func (m *model) openModelPicker(sessionOnly bool) {
	items := buildModelItems(m.cfg, m.catalogs)
	if len(items) == 0 {
		m.append(errStyle.Render("no models configured in ~/.whipcode/config.json"))
		return
	}
	if m.cfg != nil {
		recent := m.cfg.RecentModels
		if disk, ok := config.LoadRecentModels(); ok {
			recent = disk
			m.cfg.RecentModels = disk
		}
		items = withRecentModels(items, recent)
	}
	mp := &modelPicker{items: items, staleHints: staleCatalogs(m.cfg, m.catalogs), sessionOnly: sessionOnly}
	for i, it := range items { // start on the active route
		if it.model == m.modelName && it.provider == m.provName {
			mp.idx = i
			break
		}
	}
	m.mpicker = mp
}

func (m *model) modelPickerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.mpicker
	switch msg.String() {
	case "esc", "ctrl+c":
		m.mpicker = nil
	case "up", "ctrl+p", "shift+tab":
		if p.idx > 0 {
			p.idx--
		}
	case "down", "ctrl+n", "tab":
		if p.idx < len(p.view())-1 {
			p.idx++
		}
	case "backspace":
		if p.filter.backspace() {
			p.applyQuery()
			p.idx = 0
		}
	case "enter":
		v := p.view()
		if len(v) == 0 {
			return m, nil
		}
		it := v[p.idx]
		m.mpicker = nil
		return m.submitClientAction("session.model", protocol.ModelParams{Model: it.model, Provider: it.provider, PersistDefault: !p.sessionOnly}, "")
	default:
		if msg.Text == "" {
			return m, nil
		}
		p.filter.typeRunes([]rune(msg.Text))
		p.applyQuery()
		if p.idx >= len(p.view()) {
			p.idx = max(len(p.view())-1, 0)
		}
	}
	return m, nil
}
