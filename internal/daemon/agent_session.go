package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/context-labs/whip/internal/agent"
	"github.com/context-labs/whip/internal/agentdef"
	"github.com/context-labs/whip/internal/llm"
	"github.com/context-labs/whip/internal/rlm"
	sessionstore "github.com/context-labs/whip/internal/session"
	"github.com/context-labs/whip/internal/tools"
)

func (session *AgentSession) Turn(ctx context.Context, input string, authored bool, started func(), accepted func(string)) (string, error) {
	return session.RunTurn(ctx, input, nil, authored, started, accepted, nil)
}

func (session *AgentSession) TurnParts(ctx context.Context, input string, parts []llm.ContentPart, started func(), accepted func(string), presentation ...*llm.TranscriptPresentation) (string, error) {
	return session.RunTurn(ctx, input, parts, true, started, accepted, nil, presentation...)
}

// RunTurn is the only model-backed execution path for roots and descendants.
// It owns the shared delivery engine: a mailbox digest of ready mail joins
// the turn at its start, steer-class work is injected at every loop
// boundary, and everything the model saw is recorded in the turn journal so
// the caller's commit marks it delivered. Callers retain separate durable
// envelopes around its returned transcript.
func (session *AgentSession) RunTurn(ctx context.Context, input string, parts []llm.ContentPart, authored bool, started func(), _ func(string), prepare func(context.Context) (llm.Message, error), presentations ...*llm.TranscriptPresentation) (string, error) {
	session.mu.Lock()
	session.turn = turnJournal{}
	session.accountingStopped = nil
	session.mu.Unlock()
	if session.runtime != nil {
		session.runtime.observeRunTurn(session)
	}
	var release func()
	var start rlm.TurnStart
	if session.kernel != nil {
		var err error
		ctx, start, release, err = session.kernel.AcquireTurn(ctx)
		if err != nil {
			return "", err
		}
		defer release()
	}
	var presentation *llm.TranscriptPresentation
	if len(presentations) > 0 {
		presentation = presentations[0]
	}
	if prepare != nil {
		message, err := prepare(ctx)
		input, parts, presentation = message.Content, message.Parts, message.Presentation
		if err != nil {
			return "", err
		}
	}
	if err := session.refreshPrompt(ctx); err != nil {
		return "", fmt.Errorf("%w: %w", sessionstore.ErrInvalidInput, err)
	}
	if authored {
		var err error
		input, parts, err = session.prepareAuthoredInput(ctx, input, parts)
		if err != nil {
			return "", fmt.Errorf("%w: %w", sessionstore.ErrInvalidInput, err)
		}
	}
	var turnID, spanID, traceID string
	var baseSeq int
	if session.root != nil {
		var err error
		turnID, err = session.root.store.RunningTurnID(ctx, session.root.ID(), session.id)
		if err != nil {
			return "", err
		}
		if turnID != "" {
			spanID, traceID, err = session.root.store.TurnSpan(ctx, session.root.ID(), session.id, turnID)
			if err != nil {
				return "", err
			}
		}
		bounds, err := session.root.store.TranscriptBounds(ctx, session.root.ID(), session.id)
		if err != nil {
			return "", err
		}
		baseSeq = bounds.LastSeq
	}
	session.mu.Lock()
	session.turn.TurnID, session.turn.BaseSeq = turnID, baseSeq
	session.turn.SpanID, session.turn.TraceID, session.turn.LastModelCallID = spanID, traceID, ""
	session.mu.Unlock()
	defer session.finishPresentation()
	session.internPrompt(ctx)
	events := agent.Events{InputPresentation: presentation, OnStart: started, EphemeralNotices: session.hookNotices, OnEphemeral: func(text string) { session.recordEphemeral(ctx, text) }}
	if contract := session.effectiveDefinition().Output; len(contract) > 0 && string(contract) != "null" {
		check, err := session.outputContract(contract)
		if err != nil {
			return "", fmt.Errorf("%w: %w", sessionstore.ErrInvalidInput, err)
		}
		events.CheckFinal = check
	}
	events.OnMessage = session.recordTranscriptMessage
	events.OnToolsComplete = session.recordToolMetadata
	digest, receipts, err := session.mailboxDigest(ctx)
	if err != nil {
		return "", err
	}
	if digest != "" {
		for _, receipt := range receipts {
			session.recordDelivered(receipt)
		}
		if strings.TrimSpace(input) == "" && len(parts) == 0 {
			// A mailbox-triggered turn: the digest is the whole input.
			input, authored = digest, false
		} else {
			events.Prefix = []llm.Message{{Role: "user", Content: digest}}
		}
	}
	if strings.TrimSpace(input) == "" && len(parts) == 0 {
		return "", fmt.Errorf("%w: turn has no input", sessionstore.ErrInvalidInput)
	}
	events.OnBoundary = func() ([]llm.Message, error) { return session.pullSteers(ctx, turnID) }
	if notice := scratchNotice(start, session.agent.ExecutionLanguage); notice != "" {
		events.EphemeralSystem = notice
	}
	if session.root != nil {
		notice, err := session.modelBudgetNotice(ctx)
		if err != nil {
			return "", err
		}
		events.EphemeralSystem = strings.TrimSpace(events.EphemeralSystem + "\n" + notice)
	}
	// The definition's turn_start hook contributes ephemeral context for this
	// turn; it rides with every request and never enters history.
	if contribution := session.turnStart(ctx, input); contribution != "" {
		events.EphemeralSystem = strings.TrimSpace(events.EphemeralSystem + "\n" + contribution)
	}
	// Tool spans are recorded whether or not a client is streaming; the
	// stream events ride alongside when one is.
	emit := session.emit
	events.OnToolStart = func(id, name, args string) {
		session.toolSpanStart(id, name, args)
		if emit != nil {
			emit("stream.tool.started", StreamEvent{ID: id, Name: name, Args: args, TurnID: turnID, PartID: session.toolPresentationID(id)})
		}
	}
	events.OnToolEnd = func(id, name, result string) {
		session.toolSpanEnd(id, name, result)
		if emit != nil {
			emit("stream.tool.completed", StreamEvent{ID: id, Name: name, Result: result, TurnID: turnID, PartID: session.toolPresentationID(id)})
		}
	}
	events.OnText = func(text string) {
		id := session.presentationPart("text", "", text)
		if emit != nil {
			emit("stream.text", StreamEvent{Text: text, TurnID: turnID, PartID: id})
		}
	}
	events.OnThink = func(text string) {
		id := session.presentationPart("reasoning", "", text)
		if emit != nil {
			emit("stream.reasoning", StreamEvent{Text: text, TurnID: turnID, PartID: id})
		}
	}
	events.OnToolCall = func(id, name, args string) {
		partID := session.presentationPart("tool", id, "")
		if emit != nil {
			emit("stream.tool.call", StreamEvent{ID: id, Name: name, Args: args, TurnID: turnID, PartID: partID})
		}
	}
	events.OnRetry = func(event llm.RetryEvent) {
		if event.Regenerating {
			session.discardPresentation()
		}
		if emit == nil {
			return
		}
		if event.Regenerating {
			emit("stream.discard", StreamEvent{Text: strconv.Itoa(event.Discarded), TurnID: turnID})
			emit("stream.notice", StreamEvent{Text: fmt.Sprintf("response interrupted after %d characters (%v); regenerating in %s (%d of %d)", event.Discarded, event.Err, event.Delay, event.Regeneration, event.Regenerations)})
		} else {
			emit("stream.notice", StreamEvent{Text: fmt.Sprintf("request failed (%v); retrying in %s", event.Err, event.Delay)})
		}
	}
	if emit != nil {
		events.OnToolOutput = func(id, text string) {
			emit("stream.tool.output", StreamEvent{ID: id, Text: text, TurnID: turnID, PartID: session.toolPresentationID(id)})
		}
		events.OnCompactStart = func(_, _ int) { emit("stream.notice", StreamEvent{Text: "compacting context…"}) }
		events.OnCompactFallback = func(reason string) { emit("stream.notice", StreamEvent{Text: reason}) }
		events.OnUsage = func(usage llm.Usage) {
			emit("stream.usage", StreamEvent{Usage: &UsageEvent{Used: usage.PromptTokens, Size: session.agent.ContextLimit, Usage: usage}})
		}
	}
	events.OnCompaction = func(summary string, cutoff int, before []llm.Message, info agent.CompactInfo) {
		rawCutoff := agent.RawCompactionCutoff(before, cutoff)
		session.mu.Lock()
		session.turn.Compactions = append(session.turn.Compactions, turnCompaction{
			Summary: summary, Cutoff: cutoff, RawCutoff: &rawCutoff, Pinned: info.Pinned,
		})
		callID := session.turn.LastModelCallID
		session.mu.Unlock()
		session.recordCompactionOutput(ctx, callID, summary, rawCutoff, info.Fallback)
	}
	var output string
	if len(parts) > 0 {
		output, err = session.agent.TurnParts(ctx, input, parts, events)
	} else if authored {
		output, err = session.agent.TurnAuthored(ctx, input, events)
	} else {
		output, err = session.agent.Turn(ctx, input, events)
	}
	session.flushPendingAnswers()
	return output, err
}

func (session *AgentSession) recordTranscriptMessage(message llm.Message) int {
	if message.Role == "" || message.Role == "system" {
		return 0
	}
	// Tool execution later updates duration fields on the live tool calls.
	// The raw journal owns a separate slice, so reads cannot race those writes.
	message.ToolCalls = slices.Clone(message.ToolCalls)
	message.Parts = slices.Clone(message.Parts)
	session.mu.Lock()
	defer session.mu.Unlock()
	session.attachPresentationLocked(&message)
	message.RawSequence = session.turn.BaseSeq + len(session.turn.Messages) + 1
	session.turn.Messages = append(session.turn.Messages, message)
	return message.RawSequence
}

func journalCompactions(journal turnJournal) []sessionstore.RootCompaction {
	result := make([]sessionstore.RootCompaction, len(journal.Compactions))
	for i, value := range journal.Compactions {
		result[i] = sessionstore.RootCompaction{Summary: value.Summary, Cutoff: value.Cutoff, RawTailStart: value.RawTailStart, RawCutoff: value.RawCutoff, Pinned: value.Pinned}
	}
	return result
}

func (session *AgentSession) recordToolMetadata(calls []llm.ToolCall) {
	session.mu.Lock()
	defer session.mu.Unlock()
	// No later journal message is appended until this batch has settled.
	if last := len(session.turn.Messages) - 1; last >= 0 {
		session.turn.Messages[last].ToolCalls = slices.Clone(calls)
	}
}

// scratchNotice tells the model what a replaced worker revived. It is
// ephemeral: it rides with this turn's requests and never enters history.
func scratchNotice(start rlm.TurnStart, language ...string) string {
	name := "Starlark"
	if len(language) > 0 && language[0] == "javascript" {
		name = "JavaScript (QuickJS)"
	}
	const tail = " Durable state, messages, artifacts, transcripts, and workspace files remain available."
	if start.Restore == nil {
		if !start.Restarted {
			return ""
		}
		return "Runtime notice: this session's " + name + " worker was replaced and no checkpoint existed, so its globals were cleared." + tail
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Runtime notice: your %s worker restarted.", name)
	if names := start.Restore.Restored; len(names) > 0 {
		fmt.Fprintf(&b, " Scratch restored: %s (%d).", boundedNames(names, 30), len(names))
	} else {
		b.WriteString(" No scratch globals were restored.")
	}
	if len(start.Restore.Failed) > 0 {
		parts := make([]string, 0, len(start.Restore.Failed))
		for _, item := range start.Restore.Failed {
			parts = append(parts, item.Name+" ("+item.Reason+")")
		}
		fmt.Fprintf(&b, " Not restored: %s.", boundedNames(parts, 30))
	}
	b.WriteString(tail)
	return b.String()
}

func boundedNames(names []string, limit int) string {
	if len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
}

// mailboxDigest renders the ready mail for this node at turn start. It
// returns the text and the exact message revisions it showed.
func (session *AgentSession) mailboxDigest(ctx context.Context) (string, []sessionstore.MailboxReceipt, error) {
	if session.root == nil || session.id == "" {
		return "", nil, nil
	}
	digest, err := session.root.ReadMailboxDigest(ctx, session.id)
	if err != nil {
		return "", nil, err
	}
	text, receipts := renderMailboxDigest(digest)
	return text, receipts, nil
}

func (session *AgentSession) drainPendingAnswers() []llm.Message {
	session.mu.Lock()
	answers := session.turn.PendingAnswers
	session.turn.PendingAnswers = nil
	session.mu.Unlock()
	return answers
}

// flushPendingAnswers appends answered user.ask records left behind if the
// turn ended right after the tool result was recorded (for example, cancelled
// before the loop boundary fired).
func (session *AgentSession) flushPendingAnswers() {
	answers := session.drainPendingAnswers()
	if len(answers) == 0 {
		return
	}
	snapshot := session.agent.MessagesSnapshot()
	session.mu.Lock()
	canAppend := len(session.turn.Messages) > 0 && session.turn.Messages[len(session.turn.Messages)-1].Role == "tool" &&
		len(snapshot) > 1 && snapshot[len(snapshot)-1].Role == "tool"
	session.mu.Unlock()
	if !canAppend {
		return
	}
	for i := range answers {
		answers[i].RawSequence = session.recordTranscriptMessage(answers[i])
	}
	session.agent.ReplaceHistory(append(snapshot[1:], answers...))
}

// pullSteers is the shared loop-boundary hook. It injects recorded user.ask
// answers, queued human steer rows, and ready steer-class mail as user
// messages and records them in the turn journal so the commit consumes exactly
// what the model saw.
func (session *AgentSession) pullSteers(ctx context.Context, turnID string) ([]llm.Message, error) {
	if session.root == nil || session.id == "" || turnID == "" {
		return session.drainPendingAnswers(), nil
	}
	digest, err := session.root.ReadMailboxDigest(ctx, session.id)
	if err != nil {
		return nil, err
	}
	items, err := session.root.ClaimSteers(ctx, session.id, turnID)
	if err != nil {
		return nil, err
	}
	session.mu.Lock()
	for _, item := range items {
		session.turn.ClaimedInbox = append(session.turn.ClaimedInbox, item.Seq)
	}
	session.mu.Unlock()
	var out []llm.Message
	var delivered []int64
	for _, item := range items {
		message, err := session.root.decodeInboxMessage(ctx, item)
		text, parts := message.Content, message.Parts
		if err == nil {
			err = session.validateImageInput(parts)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !errors.Is(err, sessionstore.ErrInvalidInput) {
				return nil, err
			}
			if err := session.root.RejectTurnInput(ctx, session.id, turnID, item.Seq, err); err != nil {
				return nil, err
			}
			if session.emit != nil {
				session.emit("stream.notice", StreamEvent{Text: "Rejected input: " + err.Error()})
			}
			continue
		}
		delivered = append(delivered, item.Seq)
		out = append(out, llm.Message{Role: "user", Content: text, Parts: parts, Authored: true, Presentation: message.Presentation})
	}
	session.mu.Lock()
	session.turn.DeliveredInbox = append(session.turn.DeliveredInbox, delivered...)
	session.mu.Unlock()
	for _, message := range digest.Pending {
		if message.Delivery == sessionstore.MessageDeliverySteer && session.recordDelivered(sessionstore.MailboxReceipt{ID: message.ID, Revision: message.Revision}) {
			out = append(out, llm.Message{Role: "user", Content: renderMailboxLine(message, digest)})
		}
	}
	if answers := session.drainPendingAnswers(); len(answers) > 0 {
		return append(answers, out...), nil
	}
	return out, nil
}

// Observations authorize explicit mailbox controls; only delivery receipts
// participate in automatic turn acknowledgement.
func (session *AgentSession) recordObserved(receipt sessionstore.MailboxReceipt) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.observeMessageLocked(receipt)
}

func (session *AgentSession) observeMessageLocked(receipt sessionstore.MailboxReceipt) {
	if session.turn.observedMessages == nil {
		session.turn.observedMessages = map[string]int64{}
	}
	session.turn.observedMessages[receipt.ID] = receipt.Revision
}

func (session *AgentSession) messageReceipts(ids []string) []sessionstore.MailboxReceipt {
	session.mu.Lock()
	defer session.mu.Unlock()
	receipts := make([]sessionstore.MailboxReceipt, len(ids))
	for i, id := range ids {
		receipts[i] = sessionstore.MailboxReceipt{ID: id, Revision: session.turn.observedMessages[id]}
	}
	return receipts
}

func (session *AgentSession) recordDelivered(receipt sessionstore.MailboxReceipt) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.observeMessageLocked(receipt)
	if session.turn.seenMessages == nil {
		session.turn.seenMessages = map[sessionstore.MailboxReceipt]bool{}
	}
	if session.turn.seenMessages[receipt] {
		return false
	}
	session.turn.seenMessages[receipt] = true
	session.turn.DeliveredMessages = append(session.turn.DeliveredMessages, receipt)
	return true
}

func renderMailboxDigest(digest sessionstore.MailboxDigest) (string, []sessionstore.MailboxReceipt) {
	if digest.PendingTotal == 0 && digest.DeliveredOpen == 0 {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Mailbox digest: %d pending", digest.PendingTotal)
	if digest.DeliveredOpen > 0 {
		fmt.Fprintf(&b, ", %d delivered but not completed", digest.DeliveredOpen)
	}
	if !digest.NextDeferredAt.IsZero() {
		fmt.Fprintf(&b, ", next deferred message at %s", digest.NextDeferredAt.UTC().Format(time.RFC3339))
	}
	b.WriteString(". Excerpts follow; use messages.read(id=...) for a full body, messages.complete(ids=[...]) once handled, messages.defer(id=..., until=...) to revisit later.")
	ids := make([]sessionstore.MailboxReceipt, 0, len(digest.Pending))
	for _, message := range digest.Pending {
		b.WriteString("\n\n")
		b.WriteString(renderMailboxLine(message, digest))
		ids = append(ids, sessionstore.MailboxReceipt{ID: message.ID, Revision: message.Revision})
	}
	if digest.PendingTotal > len(digest.Pending) {
		fmt.Fprintf(&b, "\n\n... and %d more; use messages.list().", digest.PendingTotal-len(digest.Pending))
	}
	return b.String(), ids
}

func renderMailboxLine(message sessionstore.MailboxMessage, digest sessionstore.MailboxDigest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[message id=%s revision=%d from %s", message.ID, message.Revision, digest.Relationships[message.SenderAgentID])
	if name := digest.SenderNames[message.SenderAgentID]; name != "" {
		fmt.Fprintf(&b, " %s", name)
	}
	fmt.Fprintf(&b, " (%s) kind=%s delivery=%s", message.SenderAgentID, message.Kind, message.Delivery)
	if message.Subject != "" {
		fmt.Fprintf(&b, " subject=%s", strconv.Quote(message.Subject))
	}
	fmt.Fprintf(&b, " size=%d]", message.Body.Size)
	if message.Excerpt != "" {
		b.WriteString("\n")
		b.WriteString(message.Excerpt)
	}
	if remaining := message.Body.Size - int64(len(message.Excerpt)); remaining > 0 {
		fmt.Fprintf(&b, "\n... [%d more bytes; messages.read(id=%q)]", remaining, message.ID)
	}
	if message.EvidenceReferenceID != "" {
		fmt.Fprintf(&b, "\nevidence handle: %s", message.EvidenceReferenceID)
	}
	return b.String()
}

func (session *AgentSession) History() []llm.Message { return session.agent.MessagesSnapshot() }

func (session *AgentSession) GenerateTitle(ctx context.Context, prompt string) (string, llm.Usage, error) {
	return session.prepareTitle(prompt)(ctx)
}

// prepareTitle snapshots the route on the root actor before the request runs.
// Runtime replacement can retire the old loop without changing this request's
// client, accounting route, or usage owner. No conversation history is read.
func (session *AgentSession) prepareTitle(prompt string) func(context.Context) (string, llm.Usage, error) {
	owner := session.agent
	client, model := owner.CompactClient, owner.CompactModel
	if client == nil || model == "" {
		client, model = owner.Client, owner.Model
	}
	accounting := owner.CompactAccounting("title")
	var snapshot llm.Client
	if client != nil {
		snapshot = *client
		// One title attempt, including transport failures. Do not change the
		// conversation client's retry policy.
		snapshot.MaxRetries = 1
	}
	prompt = boundedTitleText(prompt, 300)
	return func(ctx context.Context) (string, llm.Usage, error) {
		if prompt == "" || client == nil || model == "" {
			return "", llm.Usage{}, errors.New("title requires user text and a model route")
		}
		output, usage, err := snapshot.Complete(ctx, llm.Request{
			Model: model, MaxTokens: 24, Accounting: accounting,
			Messages: []llm.Message{
				{Role: "system", Content: `Name this session based on the user's message.

Write a concise, specific topic label, usually 2–6 words. Prefer a short noun
phrase that captures the main subject or intended change. Avoid filler,
conversational phrasing, and generic words like "discussion", "request", or
"assistance" when they add no meaning.

Use sentence case: capitalize only the first word, proper nouns, and
abbreviations. Preserve the spelling and casing of technical identifiers.

Return only the title, with no quotes, markdown, or trailing punctuation.
Do not answer the user's message.`},
				{Role: "user", Content: prompt},
			},
		})
		owner.AddUsage(usage)
		if err != nil {
			return "", usage, err
		}
		title := strings.Trim(strings.TrimSpace(output), "\"'.")
		if title == "" || len([]rune(title)) > 80 || strings.ContainsAny(title, "\r\n") {
			return "", usage, errors.New("model returned an invalid title")
		}
		return title, usage, nil
	}
}

func boundedTitleText(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return value
}

func (session *AgentSession) ContextAudit() ContextAuditResult {
	messages := session.agent.MessagesSnapshot()
	result := ContextAuditResult{WorkingDirectory: session.agent.WorkingDir}
	focused := messages
	if len(messages) > 0 && messages[0].Role == "system" {
		result.Rows = append(result.Rows, ContextAuditRow{Label: "RLM system prompt", Bytes: len(messages[0].Content)})
		focused = messages[1:]
	}
	result.Rows = append(result.Rows, ContextAuditRow{
		Label: "focused conversation", Bytes: agent.EstimateTokens(focused) * 4,
		Note: fmt.Sprintf("%d messages", len(focused)),
	})
	tools := session.agent.AllTools()
	toolBytes := 0
	for _, tool := range tools {
		definition, _ := json.Marshal(tool.Def)
		toolBytes += len(definition)
	}
	result.Rows = append(result.Rows, ContextAuditRow{
		Label: "model-facing tool schemas", Bytes: toolBytes,
		Note: fmt.Sprintf("%d tool(s); recursive sessions normally expose only rlm_exec", len(tools)),
	})
	session.mu.Lock()
	applied := session.prompt
	session.mu.Unlock()
	if applied.AppliedAt.IsZero() {
		result.Rows = append(result.Rows, ContextAuditRow{Label: "environment sources", Note: "not applied yet; loaded at the next turn"})
	} else {
		result.WorkingDirectory = applied.WorkingDirectory
		result.Rows = append(result.Rows, ContextAuditRow{Label: "environment sources", Note: "applied " + applied.AppliedAt.Format(time.RFC3339) + "; file and cwd changes apply next turn"})
		for _, source := range applied.Sources {
			result.Rows = append(result.Rows, ContextAuditRow{Label: source.Kind, Bytes: source.Bytes, Note: source.Path + " · scope " + source.Scope})
		}
	}
	result.Rows = append(result.Rows, ContextAuditRow{Label: "retained history", Note: "context.history() retrieves this agent's raw transcript; current-turn entries are provisional"})
	if manager := session.root.mcpManager(); manager != nil {
		mcpTools := manager.Tools()
		mcpBytes := 0
		for _, tool := range mcpTools {
			definition, _ := json.Marshal(tool.Def)
			mcpBytes += len(definition)
		}
		result.Rows = append(result.Rows, ContextAuditRow{
			Label: "MCP host schemas", Bytes: mcpBytes,
			Note: fmt.Sprintf("%d tool(s) behind the mcp module", len(mcpTools)),
		})
	}
	return result
}

// complete runs a model-backed helper call under the same concrete session
// boundary as ordinary turns. It is intentionally private so no second model
// execution adapter can grow beside AgentSession.
func (session *AgentSession) complete(ctx context.Context, prompt string, maxTokens int) (string, llm.Usage, error) {
	explicitOutputLimit := maxTokens > 0
	if maxTokens <= 0 {
		maxTokens = session.agent.MaxTokens
	}
	request := llm.Request{
		OutputLimitExplicit: explicitOutputLimit,
		Model:               session.agent.Model, MaxTokens: maxTokens,
		Messages: []llm.Message{{Role: "user", Content: prompt}},
	}
	request.Accounting = session.agent.CallAccounting("helper")
	output, usage, err := session.agent.Client.Complete(ctx, request)
	if llm.IsAccountingError(err) {
		session.mu.Lock()
		session.accountingStopped = err
		session.mu.Unlock()
	}
	session.agent.AddUsage(usage)
	return output, usage, err
}

func (session *AgentSession) turnJournal() turnJournal {
	session.mu.Lock()
	defer session.mu.Unlock()
	return turnJournal{
		TurnID:            session.turn.TurnID,
		BaseSeq:           session.turn.BaseSeq,
		Messages:          append([]llm.Message(nil), session.turn.Messages...),
		Compactions:       append([]turnCompaction(nil), session.turn.Compactions...),
		DeliveredInbox:    append([]int64(nil), session.turn.DeliveredInbox...),
		DeliveredMessages: append([]sessionstore.MailboxReceipt(nil), session.turn.DeliveredMessages...),
		ClaimedInbox:      append([]int64(nil), session.turn.ClaimedInbox...),
		Output:            slices.Clone(session.turn.Output),
	}
}

func (session *AgentSession) Close() { session.close(true) }

func (session *AgentSession) permissionServices() *tools.Services { return session.agent.Services }

func (session *AgentSession) bind(root *Session) error {
	if session.agent.Services == nil {
		return errors.New("agent services are required")
	}
	session.agent.Services.SetMCPProvider(root.mcpProvider)
	session.agent.Services.SetDesktopBrowserProvider(root.desktopBrowserProvider)
	// Binary MCP result parts become content handles owned by this agent. The
	// id is read at call time: bind runs before a fresh agent's id is assigned.
	session.agent.Services.SetMCPAttachmentStore(func(ctx context.Context, mime string, data []byte) (string, error) {
		value, err := root.StoreContent(ctx, session.id, sessionstore.RuntimePayload{Data: data, MediaType: mime, Source: "MCP tool result"})
		if err != nil {
			return "", err
		}
		return value.ReferenceID, nil
	})
	if root.executors != nil {
		session.agent.Services.SetCustomTools(root.definition.ID, root.definitionRevision, customTools(root.definition), root.executors)
	}
	if err := session.agent.Services.BindDispatcher(root.store, root.store.Workspaces(), root.processes, root.authority); err != nil {
		return err
	}
	session.agent.SetSessionID(root.id)
	session.bindPresentation(root)
	return nil
}

func (session *AgentSession) bindPresentation(root *Session) {
	session.emit = func(kind string, event StreamEvent) {
		event.AgentID = session.id
		root.supervisor.post(workerEnvelope{kind: workerStream, stream: &streamEnvelope{kind: kind, event: event}})
	}
	session.interactive = newDaemonInteractiveRunner(session.emit)
	session.agent.Services.SetInteractive(session.interactive)
	session.agent.SetLauncher(root.supervisor.launchWorker)
}

// modelBudgetNotice describes effective ancestor limits at the turn boundary.
// Admission still checks them atomically because other agents may be spending.
func (session *AgentSession) modelBudgetNotice(ctx context.Context) (string, error) {
	budgets, err := session.root.store.InspectBudgets(ctx, session.root.ID(), session.id)
	if err != nil {
		return "", err
	}
	// The notice rides on every request of every turn, so its bytes must not
	// move between turns: exact remaining amounts would change each turn and
	// break the provider's prefix cache. It names which budgets are finite;
	// agents.inspect has the numbers when the model needs them.
	var finite []string
	incomplete := false
	for _, budget := range budgets {
		switch budget.Kind {
		case sessionstore.BudgetTokens, sessionstore.BudgetElapsed, sessionstore.BudgetCost:
			if budget.Remaining != nil {
				finite = append(finite, string(budget.Kind))
			}
			incomplete = incomplete || budget.Incomplete
		}
	}
	notice := "Model budgets (shared with ancestors): unlimited."
	if len(finite) > 0 {
		notice = "Model budgets (shared with ancestors): finite " + strings.Join(finite, ", ") + "; the rest unlimited. agents.inspect reports exact remaining amounts. Finite allowances may reduce output or stop further calls."
	}
	notice += " Concurrent requests each consume model-call time. Each request has a finite output ceiling and deadline. Provider-reported charges take precedence; missing charges use reported tokens and the call's saved prices. Unpriced calls require an unlimited monetary budget and remain marked unknown."
	if incomplete {
		notice += " Some previous usage is unconfirmed; reservation estimates are recorded separately from known usage."
	}
	return notice, nil
}

func (session *AgentSession) accountingStopError() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.accountingStopped
}

// customTools converts a definition's tools to the services declaration with
// their effective timeouts.
func customTools(definition agentdef.Definition) []tools.CustomTool {
	result := make([]tools.CustomTool, 0, len(definition.Tools))
	for _, tool := range definition.Tools {
		result = append(result, tools.CustomTool{Name: tool.Name, InputSchema: tool.InputSchema, OutputSchema: tool.OutputSchema, Timeout: tool.Timeout()})
	}
	return result
}
