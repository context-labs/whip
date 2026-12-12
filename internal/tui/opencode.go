package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/context-labs/whip/internal/tui/theme"
	"github.com/context-labs/whip/internal/tui/ui"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/context-labs/whip/internal/llm"
)

// opencode.go implements whip's "opencode" UI mode: an opt-in *structural*
// layout inspired by opencode's TUI (github.com/sst/opencode) — full-screen,
// a right-hand sidebar, and the block-glyph wordmark. It deliberately keeps
// whip's own theming (light/dark/auto) and colors; only the layout/structure
// changes. It is the only UI since 2026-09 (the inline mode was removed).
// (Display → UI mode).

// opencode's own theme palette (packages/tui/src/theme/assets/opencode.json),
// resolved against whip's OWN detected theme (mdLight/mdKnown) rather than
// lipgloss.AdaptiveColor — AdaptiveColor reads lipgloss's separate background
// detection, which desyncs from whip's in the auto/unknown case (SetUnknownTheme
// leaves lipgloss at its dark default), rendering dark panels on a light
// terminal. When the background is unknown, each role falls back to a
// terminal-palette-safe value (ANSI 0-15, or no fill) so nothing assumes
// light or dark — mirroring the markdown neutralStyle.
// ocThemeKnown reports whether whipcode resolved the terminal background — glyph
// art that depends on a bg-matched color (the prompt's ▀ shadow) must skip
// rendering when it's unknown, or it draws in the default fg (a black bar on a
// light terminal).
func ocThemeKnown() bool {
	mdMu.Lock()
	defer mdMu.Unlock()
	return mdKnown
}

// The shell is opendocker's: a left column of panels (x 1..42 behind a
// one-cell pad), a gap column, the chat, the chat's scrollbar column and, when
// toggled, the REPL panel on the right behind its own pad. Columns show only
// on terminals at least sidebarMinWidth wide; below replMinWide the REPL takes
// the left column's place instead of squeezing the chat.
const (
	leftWidth       = 42 // the left column: focus bar + panel fill
	sidebarMinWidth = 120
	replMinWide     = 150 // the REPL panel and the left column share the screen from here
	// opencodeLeftMargin is the chat's x when the left column is hidden
	// (opencode's routes/session paddingLeft=2).
	opencodeLeftMargin = 2
)

// The "whipcode" block-glyph wordmark (37 cells), drawn in the same ▀▄█
// pixel font as opencode's logo. Rendered in a single bold-foreground tone
// that tracks the active theme, the way the web wordmark tracks currentColor.
var ocLogo = []string{
	"      ▄    ▄             ▄           ",
	"█ ▄ █ █▀▀█ █ █▀▀█ ▄▀▀▀ ▄▀▀▄ ▄▀▀█ ▄▀▀▄",
	"█ █ █ █  █ █ █  █ █    █  █ █  █ █▀▀▀",
	"▀▀▀▀▀ ▀  ▀ ▀ █▀▀▀ ▀▄▄▄ ▀▄▄▀ ▀▄▄█ ▀▄▄▄",
}

// opencodeLogo renders the wordmark in the theme's foreground; it recomputes
// per call so theme and light/dark swaps repaint it automatically.
func opencodeLogo() string {
	s := currentTheme().On(currentTheme().Text, nil).Bold(true)
	var b strings.Builder
	for i, row := range ocLogo {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s.Render(row))
	}
	return b.String()
}

// opencodeHome renders the empty-state "home" screen: the wordmark logo
// centered in the given area, like opencode's home route before any messages.
func opencodeHome(width, height int) string {
	logo := opencodeLogo()
	block := lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, logo)
	return block
}

// leftVisible reports whether the left column of panels shows: a wide
// terminal, not hidden by ctrl+x b, and not displaced by the REPL panel on a
// terminal too narrow for both.
func (m *model) leftVisible() bool {
	return m.termWidth >= sidebarMinWidth && !m.sidebarHide && (!m.replPanel || m.termWidth >= replMinWide)
}

// replVisible reports whether the REPL panel shows on the right.
func (m *model) replVisible() bool { return m.replPanel && m.termWidth >= sidebarMinWidth }

// mainX is the chat column's x: past the left column and its gap, or
// opencode's bare margin when the column is hidden.
func (m *model) mainX() int {
	if m.leftVisible() {
		return 1 + leftWidth + 1
	}
	return opencodeLeftMargin
}

// The left column's panels, in order.
const (
	paneAgents = iota
	paneContext
	paneLSP
)

// paneIndex maps the config's panel name to a pane; unknown names mean Agents.
func paneIndex(name string) int {
	switch name {
	case "context":
		return paneContext
	case "lsp":
		return paneLSP
	}
	return paneAgents
}

// openPane is the expanded panel: Agents while the tree has focus, else the
// one picked with ctrl+x 1/2/3.
func (m *model) openPane() int {
	if m.agentsFocus {
		return paneAgents
	}
	return min(max(m.leftPane, paneAgents), paneLSP)
}

// paneHeights splits the column's rows between the panels: the open one takes
// what the two collapsed headers and the gap rows between them leave. A column
// too short for three headers shows the open panel alone.
func paneHeights(height, open int) [3]int {
	collapsed := 2*currentTheme().Space.PadY + 1
	var out [3]int
	if height < 3*collapsed+2 {
		out[open] = height
		return out
	}
	for i := range out {
		out[i] = collapsed
	}
	out[open] = height - 2*(collapsed+1)
	return out
}

// sidebarView renders the left column: Agents, Context and LSP panels, one
// expanded and the rest collapsed to their header row, a gap row between
// them. height is the column's rows.
func (m *model) sidebarView(height int) string {
	th := currentTheme()
	open := m.openPane()
	var out []string
	for pane, h := range paneHeights(height, open) {
		if h == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, "") // the gap row shows the frame's own background
		}
		out = append(out, m.paneView(th, pane, h, pane == open))
	}
	return strings.Join(out, "\n")
}

// paneView renders one panel at exactly height rows.
func (m *model) paneView(th *theme.Theme, pane, height int, expanded bool) string {
	bg := th.Surface.Panel
	muted := th.On(th.Muted, bg)
	p := ui.Panel{Key: strconv.Itoa(pane + 1), Width: leftWidth, Height: height, Collapsed: !expanded, Band: true}
	band := p.Inner(th) + 2
	var body []string
	switch pane {
	case paneAgents:
		p.Title, p.Focused = "Agents", m.agentsFocus
		p.Count = strconv.Itoa(max(len(m.runtimeChildren())-1, 0)) // sub-agents; the root row is always listed
		budget := height - 2*th.Space.PadY - 2                     // header row and the blank under it
		rows, more := m.agentRows(band, bg, budget)
		if more && len(rows) > 0 {
			rows[len(rows)-1] = muted.Render(" …")
		}
		if len(rows) == 0 {
			rows = []string{muted.Render("No agents yet")}
		}
		body = rows
	case paneContext:
		p.Title = "Context"
		u := m.displayUsage()
		tokens := fmtTok(u.PromptTokens + u.CompletionTokens)
		p.Count = tokens
		body = append(body, ui.ListRow{Label: "tokens", Right: tokens, Width: band}.Render(th, bg))
		if limit := m.displayContextLimit(); limit > 0 {
			used := fmt.Sprintf("%d%%", estimateTokens(m.displayMessages())*100/limit)
			p.Count = used
			body = append(body, ui.ListRow{Label: "used", Right: used, Width: band}.Render(th, bg))
		}
		for _, row := range m.accountingRows() {
			body = append(body, ui.ListRow{Label: row[0], Right: row[1], Width: band}.Render(th, bg))
		}
	case paneLSP:
		p.Title, p.Count = "LSP", "0"
		body = []string{muted.Render("No LSP servers connected")}
	}
	return p.Render(th, strings.Join(body, "\n"))
}

// opencodePrompt wraps the textarea in opencode's prompt chrome: a ┃ left bar,
// the input, a model/mode row beneath, and a padding row at the bottom. Themed
// with whip's styles (no forced colors). width is the content width. inner is
// m.input.View() (already includes the textarea's own "┃ " prompt, so we strip
// it and supply the bar ourselves for the full-height box).
func (m *model) opencodePrompt(inner string, width int) string {
	if width < 6 {
		return inner
	}
	th := currentTheme()
	ebg := th.Surface.Element
	elem := th.On(nil, ebg)
	bar := th.On(th.Info, ebg).Render("┃")
	// truncate BEFORE padding: a full-width input line (bar + 2-space gutter +
	// content) exceeds width, wraps in the terminal, and grows the alt-screen
	// frame a row past layout()'s budget — skewing every mouse-Y hit-test
	row := func(content string) string { return ui.PadRow(ansi.Truncate(content, width, ""), width, ebg) }
	var b strings.Builder
	b.WriteString(row(bar) + "\n") // paddingTop (bar continues down the whole box)
	for ln := range strings.SplitSeq(inner, "\n") {
		// The textarea pads lines to its width with PLAIN spaces (its internal
		// viewport) — a default-background tail that would punch a white stripe
		// through the box. Trim it and let ocPadTo re-pad with the box bg.
		ln = strings.TrimRight(ln, " ")
		b.WriteString(row(bar+elem.Render("  "+ln)) + "\n")
	}
	b.WriteString(row(bar) + "\n") // padding below the input, above the meta row
	// model/mode row: mode in the agent color, model in text, provider muted.
	agent := th.On(th.Info, ebg)
	txt := th.On(th.Text, ebg)
	muted := th.On(th.Muted, ebg)
	meta := agent.Render(m.ocModeLabel()) + muted.Render(" · ") + txt.Render(m.modelName) + muted.Render("  "+m.provName)
	if m.startup != nil {
		label := "Opening your session…"
		if m.beforeSession() && !m.startup.creating {
			label = "Connect a provider to get started · /connect"
		}
		if m.clientState != ClientLive && !m.startup.creating {
			label = "Connecting to this host…"
		}
		meta = muted.Render(label)
	}
	if m.clientClosed {
		meta = muted.Render("Connection ended · /quit and relaunch to retry")
	}
	b.WriteString(row(bar+elem.Render("  ")+meta) + "\n")
	b.WriteString(row(bar)) // paddingBottom: the box ends flush, like opendocker's filter box
	return b.String()
}

// opencodeUserCard renders a user turn as opencode's bordered card: a ┃ left
// bar (accent color) with one blank padding row above and below the text.
// Themed with whip's styles (no forced background), so the bar + padding give
// the card impression while honoring light/dark/auto.
func opencodeUserCard(text string, width int) string {
	if width < 4 {
		return text
	}
	th := currentTheme()
	bg := th.Surface.Panel
	bar := th.On(th.Info, bg).Render("┃")
	txt := th.On(th.Text, bg)
	lines := strings.Split(wrap(text, width-3), "\n")
	rows := append([]string{""}, lines...) // blank padding row above
	rows = append(rows, "")                // blank padding row below
	var b strings.Builder
	for i, ln := range rows {
		if i > 0 {
			b.WriteByte('\n')
		}
		content := bar // opencode draws the left bar on every card row, padding rows included
		if ln != "" {
			content = bar + txt.Render("  "+ln) // two spaces after the bar
		}
		b.WriteString(ui.PadRow(content, width, bg)) // fill the row to width with the panel bg
	}
	return b.String()
}

// ocKnightRider is opencode's generation spinner: a block bar sweeping back
// and forth (■ active over ⬝ inactive, 40ms frames).
var ocKnightRider = spinner.Spinner{
	Frames: func() []string {
		const cells, bar = 8, 3
		var f []string
		for p := 0; p <= cells-bar; p++ { // forward sweep
			f = append(f, strings.Repeat("⬝", p)+strings.Repeat("■", bar)+strings.Repeat("⬝", cells-bar-p))
		}
		for p := cells - bar - 1; p > 0; p-- { // and back
			f = append(f, strings.Repeat("⬝", p)+strings.Repeat("■", bar)+strings.Repeat("⬝", cells-bar-p))
		}
		return f
	}(),
	FPS: 80 * time.Millisecond, // half opencode's 40ms — full speed read as frantic
}

// footerView renders the full-width key-hint bar (opendocker's footer): the
// left side says what the focused thing can do right now, the right side the
// global chords. Keys in the text colour, labels muted.
func (m *model) footerView(width int) string {
	th := currentTheme()
	return ui.StatusBar{Left: " " + m.footerLeft(th), Right: ui.Hints(th, nil, m.footerRight(width)...) + " ", Width: width}.Render(th)
}

// footerRight is opencode's: the palette key and the REPL toggle. The ctrl+x
// chords stay discoverable through the leader footer and the palette.
func (m *model) footerRight(int) []string {
	if m.beforeSession() {
		return []string{"/connect", "providers", "ctrl+p", "commands"}
	}
	if m.leaderPending() {
		return nil // the left side lists every chord; the right would only repeat and crowd it
	}
	return []string{"ctrl+r", "repl", "ctrl+p", "commands"}
}

// footerLeft follows the keyboard's owner: the running turn, an armed leader
// chord, the focused agent tree, an open agent, or the working directory.
func (m *model) footerLeft(th *theme.Theme) string {
	switch {
	case m.busy:
		hint := "interrupt"
		if m.interrupt1 {
			hint = "again to interrupt"
		}
		return m.spin.View() + " " + ui.Hints(th, nil, "esc", hint)
	case m.leaderPending():
		return th.On(th.Text, nil).Render("ctrl+x") + " " + ui.Hints(th, nil, "r", "repl", "b", "sidebar", "1·2·3", "panels", "s", "stop", "t", "themes", "m", "model", "l", "sessions", "n", "new", "c", "compact", "g", "rewind", "y", "copy")
	case m.agentsFocus:
		return ui.Hints(th, nil, "↑↓", "select", "enter", "open", "ctrl+x s", "stop", "esc", "back")
	case m.agentOpen != "":
		return th.On(th.Muted, nil).Render(m.completionRoot()) + " " + ui.Hints(th, nil, "esc", "back")
	}
	return th.On(th.Muted, nil).Render(m.completionRoot())
}

// leaderPending reports whether ctrl+x is armed and waiting for its chord.
func (m *model) leaderPending() bool {
	return !m.leaderAt.IsZero() && m.nowFn().Sub(m.leaderAt) < 2*time.Second
}

func estimateTokens(messages []llm.Message) int {
	bytes := 0
	for _, message := range messages {
		bytes += len(message.TextContent())
		for _, call := range message.ToolCalls {
			bytes += len(call.Function.Name) + len(call.Function.Arguments)
		}
	}
	return (bytes + 3) / 4
}

// ocDialogRows renders the command palette as a ui.List: bold "Commands" +
// esc, a Search row, accent category headers, name-left / hint-right rows
// with the selection as a full-width primary fill.
func (m *model) ocDialogRows() []string {
	p := m.palette
	var groups []ui.ListGroup
	for _, it := range p.items {
		hint := ""
		if it.dynHint != nil {
			hint = it.dynHint(m)
		}
		if n := len(groups); n == 0 || groups[n-1].Title != it.category {
			groups = append(groups, ui.ListGroup{Title: it.category})
		}
		groups[len(groups)-1].Items = append(groups[len(groups)-1].Items, ui.ListItem{Left: it.title, Right: hint, Swatch: it.swatch})
	}
	return ui.List{
		Title: "Commands", Hint: "esc", Search: true, Query: p.filter, Groups: groups, Sel: p.idx,
		Empty: "No results found", Width: m.dialogWidth(), Height: m.dialogHeight(),
	}.Render(currentTheme())
}

// dialogWidth is the floating dialogs' panel width.
func (m *model) dialogWidth() int { return min(64, max(m.width-2, 20)) }

// dialogTop is the screen row every floating dialog starts on: a fixed
// fraction of the terminal height, so a dialog whose list shrinks under a
// filter keeps its header where the eye already is.
func (m *model) dialogTop() int {
	if m.height <= 0 {
		return 0
	}
	return max(m.height/8, 1)
}

// dialogHeight is the most rows a dialog may take: from its fixed top down to
// the last content row above the footer band; 0 (unlimited) before the terminal size is
// known.
func (m *model) dialogHeight() int {
	if m.height <= 0 {
		return 0
	}
	return max(m.height-m.dialogTop()-footerRows, 8)
}

// ocToolIcon maps a tool to opencode's inline-tool icon glyphs.
func ocToolIcon(name string) string {
	switch name {
	case "bash":
		return "$"
	case "read", "edit", "write":
		return "←"
	case "grep", "glob":
		return "✱"
	case "webfetch":
		return "%"
	case "websearch", "browser_exec", "computer_exec":
		return "◈"
	case "skill":
		return "→"
	default:
		return "⚙"
	}
}

// ocToolLabel is the display name + separator for a tool row.
func ocToolLabel(name string) (label, sep string) { return toolHeaderName(name), " " }

// ocToolRow renders a completed tool call opencode-style: indent 3, an icon,
// the tool name in text color, and the subject muted. Failed calls go red.
func ocToolRow(name, args string, failed bool) string {
	icon, subject := ocToolIcon(name), toolSubject(name, args)
	label, sep := ocToolLabel(name)
	th := currentTheme()
	if failed {
		return "   " + th.On(th.Error, nil).Render(icon+" "+label+sep+subject)
	}
	txt := th.On(th.Text, nil)
	muted := th.On(th.Muted, nil)
	return "   " + muted.Render(icon) + " " + txt.Render(label) + muted.Render(sep+subject)
}

// ocToolResult renders a tool result block: collapsed to a single muted "↳ N
// lines" hint (opencode tucks results away behind the tool row), the full body
// indented when expanded. Errors keep the error color.
func ocToolResult(lines []string, expanded, isErr bool, width int) string {
	th := currentTheme()
	style := th.On(th.Muted, nil)
	if isErr {
		style = th.On(th.Error, nil)
	}
	// short results (a launch confirmation, a one-line answer) read inline —
	// a "↳ 1 line · expand" hint for one line is pure friction
	if !expanded && len(lines) > 2 {
		return "   " + style.Render(fmt.Sprintf("↳ %d lines · ctrl+e or click expands", len(lines)))
	}
	return wrap(style.Render("   ↳ "+strings.Join(lines, "\n     ")), width)
}

// msgActions is the state of the opencode-style Message Actions dialog opened
// by clicking a message: the clicked block, the selected action, and a filter.
type msgActions struct {
	block  int // index into m.blocks
	sel    int
	filter string
}

// msgAction is one row of the Message Actions dialog.
type msgAction struct {
	name, desc string
	run        func(*model, int) tea.Cmd
}

var msgActionList = []msgAction{
	{"Revert", "undo messages and file changes", func(m *model, _ int) tea.Cmd { m.openRewind(); return nil }},
	{"Copy", "message text to clipboard", func(m *model, blk int) tea.Cmd {
		if blk >= 0 && blk < len(m.blocks) {
			copyText(ansi.Strip(m.blocks[blk].text))
			return m.showToast("Message copied to clipboard!")
		}
		return nil
	}},
	{"Fork", "create a new session", func(m *model, _ int) tea.Cmd { _, cmd := m.thinCommand("/fork"); return cmd }},
}

// msgActionItems returns the actions matching the dialog's filter.
func (a *msgActions) items() []msgAction {
	if a.filter == "" {
		return msgActionList
	}
	var out []msgAction
	for _, it := range msgActionList {
		if strings.Contains(strings.ToLower(it.name+" "+it.desc), strings.ToLower(a.filter)) {
			out = append(out, it)
		}
	}
	return out
}

// ocMsgActionRows renders the Message Actions dialog box rows.
func (m *model) ocMsgActionRows() []string {
	a := m.msgActions
	its := a.items()
	items := make([]ui.ListItem, 0, len(its))
	for _, it := range its {
		items = append(items, ui.ListItem{Left: it.name, Right: it.desc})
	}
	return ui.List{
		Title: "Message Actions", Hint: "esc", Search: true, Query: a.filter, Groups: []ui.ListGroup{{Items: items}},
		Sel: a.sel, Empty: "No results found", Width: m.dialogWidth(),
	}.Render(currentTheme())
}

// ocModelDialogRows renders the model picker as opencode's "Select model"
// dialog: Search line, provider names as accent group headers, the selected
// row a primary fill, catalog-only routes marked (new).
func (m *model) ocModelDialogRows() []string {
	p := m.mpicker
	var groups []ui.ListGroup
	for _, it := range p.view() {
		mark := ""
		if it.fromCatalog {
			mark = "(new)"
		}
		if it.recent {
			if mark != "" {
				mark = it.provider + " " + mark
			} else {
				mark = it.provider
			}
		}
		cur := "  "
		if it.model == m.modelName && it.provider == m.provName {
			cur = "● " // the current-model gutter
		}
		groupTitle := it.provider
		if it.recent {
			groupTitle = "Recent"
		}
		if n := len(groups); n == 0 || groups[n-1].Title != groupTitle {
			groups = append(groups, ui.ListGroup{Title: groupTitle})
		}
		groups[len(groups)-1].Items = append(groups[len(groups)-1].Items, ui.ListItem{Left: cur + it.model, Right: mark})
	}
	return ui.List{
		Title: "Select model", Hint: "esc", Search: true, Query: p.filter.query, Groups: groups, Sel: p.idx,
		Empty: "No results found", Footer: []string{"enter", "select", "type", "to filter"},
		Width: m.dialogWidth(), Height: m.dialogHeight(),
	}.Render(currentTheme())
}

// ocSessionDialogRows renders the resume picker as opencode's "Sessions"
// dialog: date group headers in accent, title left / age right, selected row
// a primary fill.
func (m *model) ocSessionDialogRows() []string {
	p := m.picker
	var groups []ui.ListGroup
	today := m.nowFn().Format("Mon Jan 2 2006")
	for _, meta := range p.metas {
		day := meta.UpdatedAt.Format("Mon Jan 2 2006")
		if day == today {
			day = "Today"
		}
		title := meta.Title
		if title == "" {
			title = "(untitled)"
		}
		title = ansi.Truncate(title, max(m.dialogWidth()-16, 4), "…")
		if n := len(groups); n == 0 || groups[n-1].Title != day {
			groups = append(groups, ui.ListGroup{Title: day})
		}
		groups[len(groups)-1].Items = append(groups[len(groups)-1].Items, ui.ListItem{Left: title, Right: ago(meta.UpdatedAt)})
	}
	return ui.List{
		Title: "Sessions", Hint: "esc", Groups: groups, Sel: p.idx, Empty: "No sessions",
		Footer: []string{"enter", "resume", "↑/↓", "select"}, Width: m.dialogWidth(), Height: m.dialogHeight(),
	}.Render(currentTheme())
}

// toastClearMsg expires the toast set by showToast.
type toastClearMsg struct{ at time.Time }

// showToast displays opencode's top-right toast for 5s (a new toast replaces
// the current one and resets the timer).
func (m *model) showToast(msg string) tea.Cmd { return m.toastOf(ui.Success, msg) }

// toastError reports a failed local command in the toast instead of writing
// into the transcript, which is the conversation.
func (m *model) toastError(msg string) tea.Cmd { return m.toastOf(ui.Error, msg) }

func (m *model) toastOf(kind ui.Kind, msg string) tea.Cmd {
	m.toast, m.toastKind = msg, kind
	at := m.nowFn()
	m.toastAt = at
	return tea.Tick(5*time.Second, toastClear(at))
}

// toastClear builds the tick payload carrying the toast's timestamp, so a
// stale timer can't clear a newer toast.
func toastClear(at time.Time) func(time.Time) tea.Msg {
	return func(time.Time) tea.Msg { return toastClearMsg{at: at} }
}

// toastRows renders the toast box (panel bg, success-colored side bars); View
// places it top-right.
func (m *model) toastRows() []string {
	w := min(lipgloss.Width(m.toast)+5, max(m.termWidth-10, 12))
	return []string{ui.Toast{Text: m.toast, Kind: m.toastKind, Width: w}.Render(currentTheme())}
}

// ocLeaderChord dispatches an opencode leader chord (ctrl+x then a key,
// within 2s). Returns handled=false for unknown keys.
func (m *model) ocLeaderChord(k string) (tea.Model, tea.Cmd, bool) {
	switch k {
	case "m": // model list
		return mcCmd(m.thinCommand("/model"))
	case "l": // session list
		return mcCmd(m.thinCommand("/resume"))
	case "n": // new session
		return mcCmd(m.thinCommand("/clear"))
	case "b": // sidebar toggle
		m.sidebarHide = !m.sidebarHide
		m.recalcWidth()
	case "1", "2", "3": // expand a left panel
		m.leftPane = int(k[0] - '1')
	case "r": // REPL panel in the sidebar
		m.replPanel = !m.replPanel
		m.recalcWidth()
	case "s": // stop the selected agent (tree focused) or the open one; the root is never stoppable
		target := m.agentOpen
		if m.agentsFocus {
			if children := m.runtimeChildren(); len(children) > 0 {
				target = children[min(m.agentSel, len(children)-1)].ID
			}
		}
		if a, ok := m.runtimeAgent(target); !ok || a.ParentID == "" {
			return m, nil, true
		}
		return mcCmd(m.submitClientCLI("agent.control", target))
	case "t": // theme list
		m.openThinThemePalette()
	case "c": // compact
		return mcCmd(m.thinCommand("/compact"))
	case "g": // jump back through messages (whip's rewind picker)
		m.openRewind()
	case "y": // copy last assistant message
		for _, b := range slices.Backward(m.blocks) {
			if b.kind == blockAssistant {
				copyText(ansi.Strip(b.text))
				return m, m.showToast("Message copied to clipboard!"), true
			}
		}
		return m, m.showToast("No assistant messages found"), true
	default:
		return m, nil, false
	}
	return m, nil, true
}

// mcCmd adapts a (model, cmd) pair to the chord-dispatch triple.
func mcCmd(mod tea.Model, cmd tea.Cmd) (tea.Model, tea.Cmd, bool) { return mod, cmd, true }

// recalcWidth derives the main-column width from the terminal width and the
// sidebar state (the one place this math lives: WindowSizeMsg and the
// runtime sidebar/REPL toggles both call it).
func (m *model) recalcWidth() {
	if m.termWidth == 0 {
		return
	}
	w := m.termWidth - m.mainX() - 1 // the scrollbar column
	if m.replVisible() {
		w -= m.panelWidth() + 1 // the panel and the pad at the terminal's edge
	}
	if w != m.width {
		m.width = w
		m.input.SetWidth(w - 3) // the prompt box gutter "┃  " takes three cells
		m.refreshVP()
	}
}

// msgActionsKey handles keys while the Message Actions dialog is open.
func (m *model) msgActionsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	a := m.msgActions
	items := a.items()
	switch msg.String() {
	case "esc", "ctrl+c":
		m.msgActions = nil
	case "enter":
		if a.sel < len(items) {
			m.msgActions = nil
			return m, items[a.sel].run(m, a.block)
		}
	case "up":
		if a.sel > 0 {
			a.sel--
		}
	case "down":
		if a.sel < len(items)-1 {
			a.sel++
		}
	case "backspace":
		if a.filter != "" {
			a.filter = a.filter[:len(a.filter)-1]
			a.sel = 0
		}
	default:
		if msg.Text != "" {
			a.filter += msg.Text
			a.sel = 0
		}
	}
	return m, nil
}

// ocModeLabel is the left segment of the prompt meta row. whipcode has no named
// agents like opencode's "Build"; its closest analog is the reasoning effort.
func (m *model) ocModeLabel() string {
	eff := m.displayEffort()
	if eff == "" {
		eff = "off"
	}
	label := strings.ToUpper(eff[:1]) + eff[1:]
	if m.clientView.permissionMode == "automatic" {
		label += " · full access"
	}
	return label
}

// applyOpencodeStyles installs the full-screen UI's input chrome and spinner.
// It runs at startup and again whenever the color scheme changes, because the
// input box fill is derived from the detected terminal background.
func (m *model) applyOpencodeStyles() {
	invalidateMDRenderer() // the markdown style follows the scheme; rebuild
	th := currentTheme()
	m.spin.Spinner = ocKnightRider // keep the model (and its tick ID): a new one would orphan the running loop
	m.spin.Style = th.Spinner
	// Fill the textarea with the element background so the input box reads as
	// a filled panel (opencode's prompt box).
	st := m.input.Styles()
	st.Focused.Text = th.Textarea.Focused.Text
	st.Focused.CursorLine = th.Textarea.Focused.CursorLine
	st.Focused.Placeholder = th.Textarea.Focused.Placeholder
	st.Blurred.Text = th.Textarea.Blurred.Text
	st.Blurred.Placeholder = th.Textarea.Blurred.Placeholder
	st.Cursor = th.Textarea.Cursor
	m.input.SetStyles(st)
	m.input.Focus()
}

// Accounting covers the entire agent tree and keeps the provider's charge
// separate from estimates and calls whose price is unavailable.
func (m *model) accountingRows() [][2]string {
	a := m.clientView.accounting
	if a.RootID == "" {
		return nil
	}
	rows := [][2]string{{"tree reported", fmt.Sprintf("$%.4f", float64(a.ReportedCostMicros)/1_000_000)}}
	if a.EstimatedCostCalls > 0 {
		rows = append(rows, [2]string{"tree estimated", fmt.Sprintf("$%.4f", float64(a.EstimatedCostMicros)/1_000_000)})
	}
	if a.UnknownCostCalls > 0 {
		rows = append(rows, [2]string{"cost unknown", fmt.Sprintf("%d calls", a.UnknownCostCalls)})
	}
	if a.EstimatedCalls > 0 {
		rows = append(rows, [2]string{"usage unreported", fmt.Sprintf("%d calls", a.EstimatedCalls)})
	}
	if a.PendingCalls > 0 {
		rows = append(rows, [2]string{"accounting pending", fmt.Sprintf("%d calls", a.PendingCalls)})
	}
	return rows
}
