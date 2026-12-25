package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/context-labs/whip/internal/agent"
	"github.com/context-labs/whip/internal/agentdef"
	"github.com/context-labs/whip/internal/capability"
	"github.com/context-labs/whip/internal/commandpresentation"
	"github.com/context-labs/whip/internal/config"
	"github.com/context-labs/whip/internal/llm"
	"github.com/context-labs/whip/internal/mcp"
	"github.com/context-labs/whip/internal/protocol"

	providersvc "github.com/context-labs/whip/internal/provider"

	sessionstore "github.com/context-labs/whip/internal/session"
)

var ErrStopped = errors.New("root session stopped")

// Runner is the smallest daemon seam around one model loop. Turn
// calls started exactly once after it owns its loop boundary.
type Runner interface {
	Turn(context.Context, string, bool, func(), func(string)) (string, error)
	History() []llm.Message
	Close()
}

type Closeable interface{ Close() }

type Components struct {
	Runner Runner
	MCP    Closeable
	// LoadMCP reloads host configuration; the session applies its definition filter.
	LoadMCP func(context.Context) (mcp.Filtered, error)
	Runtime Closeable
	Bind    func(context.Context, *Session) error
	// Definition is the root agent's effective definition. The zero value
	// selects the coding agent.
	Definition    agentdef.Definition
	GoalMaxRounds int
}

type contentRunner interface {
	TurnParts(context.Context, string, []llm.ContentPart, func(), func(string), ...*llm.TranscriptPresentation) (string, error)
}

type Completion struct {
	Sequence int64
	Output   string
	Err      error
}

type Receipt struct {
	Sequence int64
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	result   Completion
}

func newReceipt(sequence int64) *Receipt {
	return &Receipt{Sequence: sequence, done: make(chan struct{})}
}

func (r *Receipt) finish(result Completion) {
	r.once.Do(func() {
		r.mu.Lock()
		r.result = result
		r.mu.Unlock()
		close(r.done)
	})
}

func (r *Receipt) Done() <-chan struct{} { return r.done }
func (r *Receipt) Wait(ctx context.Context) (Completion, error) {
	select {
	case <-r.done:
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.result, nil
	case <-ctx.Done():
		return Completion{}, ctx.Err()
	}
}

type inboxReady struct{}

const (
	workerTurn          = "turn"
	workerScheduleTick  = "schedule.tick"
	workerControl       = "control"
	workerClientCommand = "client.command"
	workerStream        = "stream"
	workerTitle         = "title"
)

type workerCompletion struct {
	sequence     int64
	output       string
	err          error
	journal      turnJournal
	workspaceSeq int
	workspaceRef string
}

type turnCompaction struct {
	Summary      string
	Cutoff       int
	RawTailStart int
	RawCutoff    *int
	Pinned       bool
}

// turnJournal is everything one turn produced that the commit must persist:
// new transcript messages, compactions, and the durable items the model saw
// (steer rows injected at a boundary, mailbox messages shown or read).
type turnJournal struct {
	Presentation          *llm.TranscriptPresentation
	PresentationSerial    uint64
	PresentationTextBytes int
	PresentationProse     string // Bounded pending source, discarded once canonical prose is recorded.
	TurnID                string
	// SpanID and TraceID identify the turn's trace span; every model call,
	// cell, host call and wait of the turn parents under it.
	SpanID  string
	TraceID string
	// LastModelCallID is the attempt that most recently settled, so the tool
	// calls it emitted can name it.
	LastModelCallID string
	// PromptRef and PromptBytes point at the system prompt this turn ran
	// under, so every model call span of the turn can name what it sent.
	// EphemeralRef and EphemeralBytes point at the ephemeral text the next
	// request carries; EphemeralText is that text, so an unchanged notice is
	// not interned again.
	PromptRef         string
	PromptBytes       int
	EphemeralText     string
	EphemeralRef      string
	EphemeralBytes    int
	BaseSeq           int
	HookNotices       []string        // ephemeral lines a hook raised this turn
	Output            json.RawMessage // the final message validated against the definition's output contract
	Messages          []llm.Message
	Compactions       []turnCompaction
	DeliveredInbox    []int64
	DeliveredMessages []sessionstore.MailboxReceipt
	ClaimedInbox      []int64
	PendingAnswers    []llm.Message
	seenMessages      map[sessionstore.MailboxReceipt]bool
	observedMessages  map[string]int64
}

// rootTurn identifies the root's live turn: an inbox-triggered turn by its
// inbox sequence, a mailbox-triggered one by its turn id.
type rootTurn struct {
	seq    int64
	turnID string
}

type turnJournaler interface{ turnJournal() turnJournal }

type workerEnvelope struct {
	kind       string
	completion workerCompletion
	err        error
	control    func(context.Context) error
	controlCtx context.Context
	reply      chan error
	at         time.Time
	client     *clientCommandCompletion
	stream     *streamEnvelope
	title      *titleWork
}

type streamEnvelope struct {
	kind  string
	event StreamEvent
}

type supervisor struct {
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	mu       sync.Mutex
	stopping bool
	events   []workerEnvelope
	workers  sync.WaitGroup
}

func newSupervisor() *supervisor {
	ctx, cancel := context.WithCancel(context.Background())
	return &supervisor{ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1)}
}

func (s *supervisor) startActor(run func()) { go run() }

func (s *supervisor) launch(kind string, work func(context.Context) workerCompletion) error {
	if !s.launchWorker(kind, func() { s.post(workerEnvelope{kind: kind, completion: work(s.ctx)}) }) {
		return ErrStopped
	}
	return nil
}

func (s *supervisor) launchWorker(kind string, work func()) bool {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return false
	}
	s.workers.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.workers.Done()
		defer func() {
			if value := recover(); value != nil {
				s.post(workerEnvelope{kind: kind, err: panicError(kind, value)})
			}
		}()
		work()
	}()
	return true
}

func (s *supervisor) report(kind string, err error) {
	s.post(workerEnvelope{kind: kind, err: fmt.Errorf("%s: %w", kind, err)})
}

func (s *supervisor) post(event workerEnvelope) {
	s.mu.Lock()
	if event.kind == workerStream && event.stream != nil && len(s.events) > 0 {
		last := &s.events[len(s.events)-1]
		if last.kind == workerStream && last.stream != nil && last.stream.kind == event.stream.kind &&
			last.stream.event.AgentID == event.stream.event.AgentID && last.stream.event.ID == event.stream.event.ID {
			switch event.stream.kind {
			case "stream.text", "stream.reasoning", "stream.terminal.output":
				if len(last.stream.event.Text)+len(event.stream.event.Text) <= 32<<10 {
					last.stream.event.Text += event.stream.event.Text
					s.mu.Unlock()
					return
				}
			case "stream.tool.call", "stream.tool.output":
				last.stream.event = event.stream.event
				s.mu.Unlock()
				return
			}
		}
	}
	s.events = append(s.events, event)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *supervisor) take() []workerEnvelope {
	s.mu.Lock()
	events := append([]workerEnvelope(nil), s.events...)
	s.events = nil
	s.mu.Unlock()
	return events
}

func (s *supervisor) stop() {
	s.mu.Lock()
	if !s.stopping {
		s.stopping = true
		s.cancel()
	}
	s.mu.Unlock()
}

func (s *supervisor) wait() {
	s.workers.Wait()
}

type Session struct {
	titleChanged func(string)
	providers    *providersvc.ProviderService
	store        *sessionstore.Store
	processes    *capability.ProcessManager // borrowed from the daemon; roots stop only their scope
	// Identity is fixed for the root's lifetime. Saved facts (title, goal,
	// archive state, directory) are read from the store when a decision needs
	// them; nothing here mirrors the sessions row.
	id                 string
	kind               sessionstore.SessionKind
	engine             string
	definitionRevision string
	// model, provider and effort are the installed runner's selection, assigned
	// only when a runner is installed or its effort changes.
	model, provider, effort string
	authority               capability.Authority
	definition              agentdef.Definition
	executors               *executorRegistry // custom tool executors; nil when no daemon owns the root
	browserProviders        *browserProviders
	runner                  Runner
	mcpMu                   sync.RWMutex
	mcp                     Closeable
	loadMCP                 func(context.Context) (mcp.Filtered, error) // guarded by mcpMu
	mcpServers              []string                                    // definition filter, guarded by mcpMu
	mcpGeneration           uint64                                      // changes when the runtime/loader is replaced
	runtime                 Closeable
	factory                 Factory
	supervisor              *supervisor
	mailbox                 chan inboxReady
	done                    chan struct{}

	admitMu  sync.RWMutex
	stopping bool
	terminal bool

	waitMu     sync.Mutex
	receipts   map[int64][]*Receipt
	err        error
	goalRounds int
	goalMax    int

	running            *rootTurn
	turnCancel         context.CancelFunc
	runConfig          *runConfiguration // last run.configure, re-applied to a replacement runtime
	clientBusy         bool
	clientIntegrations int
	clientPreparing    bool
	reloadPending      bool
	titleWork          *titleWork
	deferredWake       time.Time

	accountingMu      sync.Mutex
	pendingAccounting map[string]llm.ModelAttemptResult

	questions questionRegistry // open user.ask prompts, keyed by question id
}

// effectiveDefinition selects the coding agent when a factory names none.
func effectiveDefinition(components Components) agentdef.Definition {
	if components.Definition.ID == "" {
		return agentdef.Coding()
	}
	return components.Definition
}

// runConfiguration is the last accepted run.configure payload. It is applied
// to the live runner and re-applied when a model change replaces the runtime,
// so per-session run behavior has one owner.
type runConfiguration struct {
	system   string
	maxTurns int
	headless bool
	cacheKey string
}

func newSession(store *sessionstore.Store, processes *capability.ProcessManager, meta sessionstore.Meta, authority capability.Authority, components Components, factories ...Factory) *Session {
	goalMax := components.GoalMaxRounds
	if goalMax <= 0 {
		goalMax = config.DefaultGoalMaxRounds
	}
	root := &Session{
		store: store, processes: processes, id: meta.ID, kind: meta.Kind, engine: meta.ExecutionEngine, definitionRevision: meta.DefinitionRevision,
		model: meta.Model, provider: meta.Provider, effort: meta.Effort, authority: authority, definition: effectiveDefinition(components), runner: components.Runner, mcp: components.MCP, loadMCP: components.LoadMCP, mcpServers: slices.Clone(effectiveDefinition(components).MCP.Servers), runtime: components.Runtime,
		supervisor: newSupervisor(), mailbox: make(chan inboxReady, 1), done: make(chan struct{}),
		receipts: make(map[int64][]*Receipt), goalMax: goalMax,
	}
	if len(factories) > 0 {
		root.factory = factories[0]
	}
	return root
}

func (s *Session) ID() string      { return s.id }
func (s *Session) AgentID() string { return s.authority.AgentID }

// WorkingDirectory is the saved directory from the sessions row. The
// installed runner owns the directory that commands actually run in.
func (s *Session) WorkingDirectory() string {
	meta, err := s.store.LoadMeta(s.id)
	if err != nil {
		return ""
	}
	return meta.CWD
}
func (s *Session) Done() <-chan struct{} { return s.done }

func (s *Session) Err() error {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	return s.err
}

// History reads only committed reconstruction state, never the live runner.
func (s *Session) History() (sessionstore.Meta, []llm.Message, error) {
	return s.store.Load(s.id)
}

func (s *Session) Submit(ctx context.Context, text string) (*Receipt, error) {
	if s.kind != sessionstore.SessionKindAgent {
		return nil, errors.New("tool-host sessions cannot submit model turns")
	}
	return routeControlValue(s, ctx, func(actorCtx context.Context) (*Receipt, error) {
		return s.enqueue(actorCtx, "submit", text, true)
	})
}

func (s *Session) Steer(ctx context.Context, text string) (*Receipt, error) {
	if s.kind != sessionstore.SessionKindAgent {
		return nil, errors.New("tool-host sessions cannot steer model turns")
	}
	return routeControlValue(s, ctx, func(actorCtx context.Context) (*Receipt, error) {
		return s.enqueue(actorCtx, "steer", text, true)
	})
}

// AdmitCommand binds one stable protocol command to the root actor's durable
// inbox. Matching retries attach to the existing sequence or terminal result.
func (s *Session) AdmitCommand(ctx context.Context, admission sessionstore.CommandAdmission) (sessionstore.CommandAdmissionResult, *Receipt, error) {
	return s.admitCommand(ctx, admission, true)
}

// AcceptCommand admits durable inbox work without retaining a process-local waiter.
func (s *Session) AcceptCommand(ctx context.Context, admission sessionstore.CommandAdmission) (sessionstore.CommandAdmissionResult, error) {
	result, _, err := s.admitCommand(ctx, admission, false)
	return result, err
}

func (s *Session) admitCommand(ctx context.Context, admission sessionstore.CommandAdmission, wait bool) (sessionstore.CommandAdmissionResult, *Receipt, error) {
	admission.Scope = sessionstore.CommandScopeRoot
	admission.RootID = s.id
	admission.AgentID = s.authority.AgentID
	admission.Payload.Data = slices.Clone(admission.Payload.Data)
	type admittedCommand struct {
		result  sessionstore.CommandAdmissionResult
		receipt *Receipt
	}
	admitted, err := routeControlValue(s, ctx, func(actorCtx context.Context) (admittedCommand, error) {
		result, err := s.store.AdmitCommand(actorCtx, admission)
		if err != nil {
			return admittedCommand{}, err
		}
		if result.New {
			s.initializeTitle(result.TitleInitialization)
			s.notify()
		}
		if !wait {
			return admittedCommand{result: result}, nil
		}
		receipt := newReceipt(result.Command.IngressSeq)
		switch {
		case result.Command.Status == "queued" || result.Command.Status == "running" || result.Command.Status == "waiting":
			s.register(receipt)
		case sessionstore.IsTerminalCommandStatus(result.Command.Status):
			output, resolveErr := s.store.ResolveRuntimeValue(actorCtx, s.id, result.Command.Outcome)
			if resolveErr != nil {
				receipt.finish(Completion{Sequence: result.Command.IngressSeq, Err: resolveErr})
			} else if result.Command.Status == "succeeded" {
				text, _ := commandpresentation.Decode(result.Command.Operation, output, result.Command.Status)
				receipt.finish(Completion{Sequence: result.Command.IngressSeq, Output: text})
			} else {
				_, message := commandpresentation.Decode(result.Command.Operation, output, result.Command.Status)
				if message == "" {
					message = "command is " + result.Command.Status
				}
				receipt.finish(Completion{Sequence: result.Command.IngressSeq, Err: errors.New(message)})
			}
		default:
			receipt.finish(Completion{Sequence: result.Command.IngressSeq, Err: fmt.Errorf("command is %s", result.Command.Status)})
		}
		return admittedCommand{result: result, receipt: receipt}, nil
	})
	if err != nil {
		return sessionstore.CommandAdmissionResult{}, nil, err
	}
	return admitted.result, admitted.receipt, nil
}

func (s *Session) Snapshot(ctx context.Context) (sessionstore.RootSnapshot, error) {
	return routeControlValue(s, ctx, func(actorCtx context.Context) (sessionstore.RootSnapshot, error) {
		s.questions.mu.Lock()
		defer s.questions.mu.Unlock()
		snapshot, err := s.store.SnapshotRoot(actorCtx, s.id)
		if err == nil {
			snapshot.Questions = s.questions.openLocked() // in memory, not in the store: a mid-question client has no question.pending to replay
		}
		return snapshot, err
	})
}

func (s *Session) hasRunningAgent() bool {
	if s.running != nil {
		return true
	}
	runtime, ok := s.runtime.(interface{ HasRunningAgents() bool })
	return ok && runtime.HasRunningAgents()
}

func (s *Session) enqueueWake(kind, text string) {
	if _, err := s.enqueue(context.Background(), kind, text, false); err != nil && !errors.Is(err, ErrStopped) {
		s.supervisor.report(kind+" wake", err)
	}
}

func (s *Session) enqueue(ctx context.Context, kind, text string, receipt bool) (*Receipt, error) {
	s.admitMu.RLock()
	if s.stopping {
		s.admitMu.RUnlock()
		return nil, ErrStopped
	}
	origin := "internal"
	if receipt {
		origin = "client"
	}
	sequence, err := s.store.EnqueueInbox(ctx, sessionstore.InboxEnqueue{
		RootID: s.id, AgentID: s.authority.AgentID, Kind: kind, Origin: origin,
		Payload: sessionstore.RuntimePayload{Data: []byte(text), MediaType: "text/plain", Source: kind},
	})
	if err != nil {
		s.admitMu.RUnlock()
		return nil, err
	}
	if receipt {
		s.initializeTitle(sequence.TitleInitialization)
	}
	var result *Receipt
	if receipt {
		result = newReceipt(sequence.InboxSeq)
		s.register(result)
	}
	s.admitMu.RUnlock()
	s.notify()
	if !receipt {
		return nil, nil //nolint:nilnil // internal wake messages intentionally have no receipt
	}
	return result, nil
}

func (s *Session) notify() {
	select {
	case s.mailbox <- inboxReady{}:
	default:
	}
}

func (s *Session) register(receipt *Receipt) {
	s.waitMu.Lock()
	s.receipts[receipt.Sequence] = append(s.receipts[receipt.Sequence], receipt)
	s.waitMu.Unlock()
}

func (s *Session) settle(sequence int64, result Completion) {
	s.waitMu.Lock()
	receipts := s.receipts[sequence]
	delete(s.receipts, sequence)
	s.waitMu.Unlock()
	for _, receipt := range receipts {
		receipt.finish(result)
	}
}

// routeControl serializes a reply-bearing operation through the root actor.
// After admission, cancellation or shutdown means the result is unavailable;
// it does not establish that the operation had no effect. Result-bearing
// callers must use routeControlValue instead of sharing variables with the actor.
func (s *Session) routeControl(ctx context.Context, control func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.admitMu.RLock()
	if s.stopping {
		s.admitMu.RUnlock()
		return ErrStopped
	}
	reply := make(chan error, 1)
	s.supervisor.post(workerEnvelope{kind: workerControl, control: control, controlCtx: ctx, reply: reply})
	s.admitMu.RUnlock()
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		// Prefer a completed result when cancellation and the reply coincide.
		select {
		case err := <-reply:
			return err
		default:
			return ctx.Err()
		}
	case <-s.supervisor.ctx.Done():
		select {
		case err := <-reply:
			return err
		default:
			return ErrStopped
		}
	}
}

// routeControlValue transfers ownership of the result through a buffered
// channel, so an actor may safely finish after its caller stops waiting.
func routeControlValue[T any](s *Session, ctx context.Context, control func(context.Context) (T, error)) (T, error) {
	result := make(chan T, 1)
	err := s.routeControl(ctx, func(actorCtx context.Context) error {
		value, err := control(actorCtx)
		result <- value
		return err
	})
	select {
	case value := <-result:
		return value, err
	default:
		var zero T
		return zero, err
	}
}

func (s *Session) Stop() {
	s.requestStop(true)
	<-s.done
}

func (s *Session) requestStop(terminal bool) {
	s.admitMu.Lock()
	s.terminal = s.terminal || terminal
	if !s.stopping {
		s.stopping = true
		s.supervisor.cancel()
	}
	s.admitMu.Unlock()
}

func (s *Session) isTerminal() bool {
	s.admitMu.RLock()
	defer s.admitMu.RUnlock()
	return s.terminal
}

func (s *Session) run() {
	var actorErr error
	failed := false
	func() {
		defer func() {
			if value := recover(); value != nil {
				failed = true
				actorErr = panicError("actor", value)
			}
		}()
		if err := s.actor(); err != nil && s.supervisor.ctx.Err() == nil {
			failed = true
			actorErr = err
		}
	}()

	s.admitMu.Lock()
	s.stopping = true
	s.admitMu.Unlock()
	s.supervisor.stop()
	// Settle replies before closing components or waiting for workers: either
	// may be waiting on a worker that routed a control through this actor.
	cleanupErr := s.flushPendingEvents()
	cleanupErr = errors.Join(cleanupErr, safeClose("runner", s.runner.Close))
	if manager := s.swapMCP(nil); manager != nil {
		cleanupErr = errors.Join(cleanupErr, safeClose("mcp", manager.Close))
	}
	if s.runtime != nil {
		cleanupErr = errors.Join(cleanupErr, safeClose("runtime", s.runtime.Close))
	}
	cleanupErr = errors.Join(cleanupErr, s.processes.StopRoot(s.id))
	// Settle control calls that were admitted before stopping. Some of those
	// callers are supervised workers, so waiting for workers first would leave
	// each side waiting on the other.
	cleanupErr = errors.Join(cleanupErr, s.flushPendingEvents())
	cleanupErr = errors.Join(cleanupErr, s.drainWorkers())
	// Retained provider results get one bounded DB-only settlement retry before
	// terminal recovery substitutes estimates for unresolved attempts.
	cleanupErr = errors.Join(cleanupErr, s.flushPendingAccounting())
	if failed {
		_, err := s.store.FailRoot(context.Background(), s.id, actorErr.Error())
		cleanupErr = errors.Join(cleanupErr, err)
	} else if s.isTerminal() {
		_, err := s.store.StopRoot(context.Background(), s.id, ErrStopped.Error())
		cleanupErr = errors.Join(cleanupErr, err)
	} else {
		_, err := s.store.InterruptRoot(context.Background(), s.id, ErrStopped.Error())
		cleanupErr = errors.Join(cleanupErr, err)
	}
	if failed {
		s.finish(errors.Join(actorErr, cleanupErr))
	} else {
		s.finish(errors.Join(ErrStopped, cleanupErr))
	}
}

func (s *Session) actor() error {
	if err := s.dispatch(); err != nil {
		return err
	}
	for {
		select {
		case <-s.supervisor.ctx.Done():
			return s.supervisor.ctx.Err()
		case <-s.mailbox:
			if err := s.dispatch(); err != nil {
				return err
			}
		case <-s.supervisor.wake:
			if err := s.processWorkerBatch(s.supervisor.take()); err != nil {
				return err
			}
			if err := s.dispatch(); err != nil {
				return err
			}
		}
	}
}

// processWorkerBatch owns every reply in a taken batch until it is settled,
// including the current event if its handler returns early or panics.
func (s *Session) processWorkerBatch(events []workerEnvelope) (err error) {
	next := 0
	defer func() {
		if value := recover(); value != nil {
			err = panicError("actor event", value)
		}
		if err != nil {
			for i := next; i < len(events); i++ {
				replyErr := ErrStopped
				if i == next {
					replyErr = err
				}
				s.replyWorkerEvent(&events[i], CommandResult{}, replyErr)
			}
		}
	}()
	for ; next < len(events); next++ {
		if err := s.handleWorkerEvent(&events[next]); err != nil {
			return err
		}
	}
	return nil
}

// replyWorkerEvent is the only sender for actor-owned replies. Clearing the
// channel transfers ownership and lets batch cleanup safely revisit an event.
func (s *Session) replyWorkerEvent(event *workerEnvelope, result CommandResult, err error) {
	if err != nil && event.client != nil {
		event.client.replacement.close()
	}
	if event.reply != nil {
		reply := event.reply
		event.reply = nil
		reply <- err
	}
	if event.client != nil && event.client.reply != nil {
		reply := event.client.reply
		event.client.reply = nil
		reply <- clientCommandReply{result: result, err: err}
	}
}

func (s *Session) handleWorkerEvent(event *workerEnvelope) error {
	if event.err != nil {
		return event.err
	}
	switch event.kind {
	case workerControl:
		ctx := event.controlCtx
		if ctx == nil {
			ctx = s.supervisor.ctx
		}
		if err := ctx.Err(); err != nil {
			s.replyWorkerEvent(event, CommandResult{}, err)
			return nil
		}
		if s.supervisor.ctx.Err() != nil {
			s.replyWorkerEvent(event, CommandResult{}, ErrStopped)
			return nil
		}
		ctx, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(s.supervisor.ctx, cancel)
		defer func() { stop(); cancel() }()
		err := errors.New("actor control is missing")
		if event.control != nil {
			err = event.control(ctx)
		}
		s.replyWorkerEvent(event, CommandResult{}, err)
	case workerClientCommand:
		result, err := s.completeClientCommand(event.client)
		s.replyWorkerEvent(event, result, err)
		return err
	case workerStream:
		return s.recordStreamEvent(event.stream)
	case workerScheduleTick:
		return s.fireDueSchedules(event.at)
	case workerTitle:
		s.completeTitle(event.title)
	case workerTurn:
		return s.completeTurn(event.completion)
	}
	return nil
}

func (s *Session) flushPendingEvents() error {
	events := s.supervisor.take()
	var flushErr error
	// Answer the whole batch before best-effort stream persistence, which may
	// itself fail. No late stream event can strand an admitted control.
	for i := range events {
		flushErr = errors.Join(flushErr, events[i].err)
		s.replyWorkerEvent(&events[i], CommandResult{}, ErrStopped)
	}
	for _, event := range events {
		if event.kind == workerStream {
			flushErr = errors.Join(flushErr, s.recordStreamEvent(event.stream))
		}
	}
	return flushErr
}

func (s *Session) drainWorkers() error {
	done := make(chan struct{})
	go func() {
		s.supervisor.wait()
		close(done)
	}()
	var drainErr error
	for {
		select {
		case <-done:
			return errors.Join(drainErr, s.flushPendingEvents())
		case <-s.supervisor.wake:
			drainErr = errors.Join(drainErr, s.flushPendingEvents())
		}
	}
}

func (s *Session) recordStreamEvent(stream *streamEnvelope) error {
	if stream == nil || stream.kind == "" {
		return errors.New("worker stream event is incomplete")
	}
	payload, err := json.Marshal(stream.event)
	if err != nil {
		return err
	}
	if len(payload) > sessionstore.InlineValueLimit {
		value, err := s.store.StoreContent(s.supervisor.ctx, sessionstore.ContentGrant{
			RootID: s.id, Scope: sessionstore.ContentGrantRoot,
		}, sessionstore.RuntimePayload{Data: payload, MediaType: "application/json", Source: stream.kind})
		if err != nil {
			return err
		}
		event := stream.event
		// Keep complete small fields; partial JSON arguments/results would invent
		// parse failures. Full bodies stay explicitly readable through the handle.
		if len(event.Text) > 1024 {
			event.Text = ""
		}
		if len(event.Args) > 1024 {
			event.Args = ""
		}
		if len(event.Result) > 1024 {
			if stream.kind == "stream.cell.host" && event.HostStatus == "" {
				event.HostStatus = "failed"
			}
			event.Result = ""
		}
		event.Accounting, event.Usage = nil, nil
		payload, err = json.Marshal(protocol.ContentEventPayload{
			StreamEvent: event,
			Content: protocol.ContentHandle{
				ReferenceID: value.ReferenceID, Digest: value.Digest,
				Size: value.Size, MediaType: value.MediaType, Source: value.Source,
			}, Truncated: true,
		})
		if err != nil {
			return err
		}
	}
	_, err = s.store.AppendRootEvent(s.supervisor.ctx, s.id, stream.kind, sessionstore.RuntimePayload{
		Data: payload, MediaType: "application/json", Source: stream.kind,
	})
	return err
}

// dispatch starts the root's next turn when it is idle: the oldest queued
// inbox row first (one at a time), otherwise a mailbox-triggered turn when
// ready mail exists. Steer-class work arriving during a turn is injected by
// the shared boundary hook in AgentSession.RunTurn, not here.
func (s *Session) dispatch() error {
	if s.clientBusy || s.running != nil {
		return nil
	}
	ctx := s.supervisor.ctx
	// The write lock excludes enqueue's read-locked publication window, so a
	// row is never claimed before its receipt is registered.
	s.admitMu.Lock()
	items, err := s.store.LoadQueuedInbox(ctx, s.id, s.authority.AgentID, 0, 1)
	s.admitMu.Unlock()
	if err != nil {
		return err
	}
	var current rootTurn
	var input *sessionstore.InboxItem
	authored := false
	if len(items) > 0 {
		item := items[0]
		input = &item
		authored = item.Kind == "submit" || item.Kind == "submit.parts" || item.Kind == "steer" || item.Kind == "steer.parts"
		if err := s.store.StartRootTurn(ctx, s.id, s.authority.AgentID, item.Seq); err != nil {
			return err
		}
		current.seq = item.Seq
	} else {
		work, err := s.store.AgentWorkStatus(ctx, s.id, s.authority.AgentID, time.Now())
		if err != nil {
			return err
		}
		if !work.HasReadyMail {
			s.scheduleDeferredWake(work.NextDeferredAt)
			return nil
		}
		if blocked, err := s.store.RootMailboxNeedsInput(ctx, s.id, s.authority.AgentID); err != nil || blocked {
			return err
		}
		turnID, err := s.store.StartRootMailboxTurn(ctx, s.id, s.authority.AgentID)
		if err != nil {
			return err
		}
		current.turnID = turnID
	}
	s.running = &current
	historyLength := len(s.runner.History())
	turnCtx, turnCancel := context.WithCancel(ctx)
	s.turnCancel = turnCancel
	return s.supervisor.launch(workerTurn, func(context.Context) workerCompletion {
		var text string
		var parts []llm.ContentPart
		var presentation *llm.TranscriptPresentation
		if input != nil {
			var err error
			message, decodeErr := s.decodeInboxMessage(turnCtx, *input)
			text, parts, presentation, err = message.Content, message.Parts, message.Presentation, decodeErr
			if err != nil {
				return workerCompletion{sequence: current.seq, err: err}
			}
		}
		content, _ := s.runner.(contentRunner)
		if len(parts) > 0 && content == nil {
			return workerCompletion{sequence: current.seq, err: fmt.Errorf("%w: session runner does not support content parts", sessionstore.ErrInvalidInput)}
		}
		workspaceRef := ""
		workspace, snapshotsWorkspace := s.runner.(workspaceSnapshotRunner)
		if snapshotsWorkspace {
			workspaceRef = workspace.CaptureWorkspace(turnCtx)
		}
		started := func() {}
		accepted := func(string) {}
		var output string
		var err error
		if len(parts) > 0 {
			output, err = content.TurnParts(turnCtx, text, parts, started, accepted, presentation)
		} else {
			output, err = s.runner.Turn(turnCtx, text, authored, started, accepted)
		}
		journal := turnJournal{}
		if source, ok := s.runner.(turnJournaler); ok {
			journal = source.turnJournal()
		} else if history := s.runner.History(); historyLength <= len(history) {
			journal.Messages = append(journal.Messages, history[historyLength:]...)
		}
		if workspaceRef != "" && workspace.WorkspaceClean(turnCtx) {
			workspace.DropWorkspaceSnapshot(turnCtx, workspaceRef)
			workspaceRef = ""
		}
		return workerCompletion{
			sequence: current.seq, output: output, err: err, journal: journal,
			workspaceSeq: historyLength, workspaceRef: workspaceRef,
		}
	})
}

// scheduleDeferredWake arms one in-memory wake for the earliest deferred
// message so the actor re-derives readiness when it matures.
func (s *Session) scheduleDeferredWake(at time.Time) {
	if at.IsZero() {
		return
	}
	if !s.deferredWake.IsZero() && s.deferredWake.After(time.Now()) && !at.Before(s.deferredWake) {
		return
	}
	s.deferredWake = at
	time.AfterFunc(max(time.Until(at), 0)+time.Second, s.notify)
}

func (s *Session) inboxText(item sessionstore.InboxItem) (string, error) {
	text, _, err := s.inboxInput(item)
	return text, err
}

func (s *Session) inboxInput(item sessionstore.InboxItem) (string, []llm.ContentPart, error) {
	return s.decodeInboxInput(s.supervisor.ctx, item)
}

func (s *Session) decodeInboxInput(ctx context.Context, item sessionstore.InboxItem) (string, []llm.ContentPart, error) {
	message, err := s.decodeInboxMessage(ctx, item)
	return message.Content, message.Parts, err
}

func (s *Session) decodeInboxMessage(ctx context.Context, item sessionstore.InboxItem) (llm.Message, error) {
	data, err := s.store.ResolveInboxPayload(ctx, item)
	if err != nil {
		return llm.Message{}, err
	}
	message := llm.Message{Role: "user", Authored: true}
	if item.Kind != "submit.parts" && item.Kind != "steer.parts" {
		message.Content = string(data)
		return message, nil
	}
	var payload SubmitPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return llm.Message{}, fmt.Errorf("%w: invalid content-parts submission", sessionstore.ErrInvalidInput)
	}
	presentation, err := designContextPresentation(payload)
	if err != nil {
		return llm.Message{}, err
	}
	if presentation.DesignContext != nil {
		message.Presentation = &presentation
	}
	message.Content, message.Parts, err = s.resolveAttachments(ctx, item.AgentID, payload)
	return message, err
}

func (s *Session) completeTurn(completion workerCompletion) error {
	if s.running == nil || s.running.seq != completion.sequence {
		return fmt.Errorf("turn completion sequence %d has no matching turn", completion.sequence)
	}
	current := *s.running
	acknowledged := append([]int64(nil), completion.journal.DeliveredInbox...)
	errorText := ""
	status := "succeeded"
	if completion.err != nil {
		errorText = completion.err.Error()
		status = "failed"
		if errors.Is(completion.err, context.Canceled) {
			status = "cancelled"
		}
	}
	clearGoal := false
	goalContinuation := ""
	if completion.err == nil && s.definition.Surface.GoalLoop {
		// The goal is a saved fact: goal.set, goal.run and goal.from-context
		// write it to the store, so read it there at the decision boundary.
		saved, err := s.store.LoadMeta(s.id)
		if err != nil {
			return err
		}
		if saved.Goal != "" {
			if agent.GoalMet(completion.output) {
				clearGoal = true
			} else if s.goalRounds < s.goalMax {
				goalContinuation = agent.GoalContinuePrompt(saved.Goal)
			}
		}
	}
	outcome := completion.output
	if completion.err != nil {
		outcome = completion.err.Error()
	}
	if err := s.store.CommitRootTurn(s.supervisor.ctx, sessionstore.RootTurnCommit{
		RootID: s.id, AgentID: s.authority.AgentID, InboxSeq: current.seq, TurnID: current.turnID,
		AcknowledgedInbox: acknowledged, DeliveredMessages: completion.journal.DeliveredMessages,
		Messages: completion.journal.Messages, Compactions: journalCompactions(completion.journal),
		WorkspaceSeq: completion.workspaceSeq, WorkspaceRef: completion.workspaceRef,
		ClearGoal: clearGoal, GoalContinuation: goalContinuation, Status: status, Error: errorText,
		Outcome: sessionstore.RuntimePayload{Data: encodeTurnOutcome(outcome, completion.journal.Output, completion.err), MediaType: "application/json", Source: "command outcome"},
	}); err != nil {
		return err
	}
	if clearGoal {
		s.goalRounds = 0
	} else if goalContinuation != "" {
		s.goalRounds++
	}
	// Steers injected at a boundary were consumed by the commit; their
	// receipts settle without an output of their own.
	for _, seq := range acknowledged {
		s.settle(seq, Completion{Sequence: seq, Err: completion.err})
	}
	for _, seq := range completion.journal.ClaimedInbox {
		if !slices.Contains(acknowledged, seq) {
			s.settle(seq, Completion{Sequence: seq, Err: errors.New("input interrupted before delivery")})
		}
	}
	s.running = nil
	if s.turnCancel != nil {
		s.turnCancel()
		s.turnCancel = nil
	}
	if current.seq > 0 {
		s.settle(current.seq, Completion{Sequence: current.seq, Output: completion.output, Err: completion.err})
	}
	s.startPendingReload()
	return nil
}

func (s *Session) applyPendingReloadAfterAgent() {
	_ = s.routeControl(context.Background(), func(ctx context.Context) error {
		s.startPendingReload()
		return nil
	})
}

type titleWork struct {
	cancel      context.CancelFunc
	placeholder string
	title       string
	err         error
}

// initializeTitle runs only for the admission that committed the fallback.
func (s *Session) initializeTitle(initial *sessionstore.TitleInitialization) {
	if initial == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.supervisor.ctx, 5*time.Second)
	defer cancel()
	if err := s.publishTitle(ctx, initial.Title); err != nil {
		slog.Warn("publish initial session title", "root_id", s.id, "error", err)
	}
	if !s.definition.Surface.AutoTitle || utf8.RuneCountInString(initial.Title) < 20 {
		return
	}
	runner, ok := s.runner.(interface {
		GenerateTitle(context.Context, string) (string, llm.Usage, error)
	})
	if !ok {
		return
	}
	generate := func(ctx context.Context) (string, llm.Usage, error) {
		return runner.GenerateTitle(ctx, initial.Prompt)
	}
	if prepared, ok := s.runner.(interface {
		prepareTitle(string) func(context.Context) (string, llm.Usage, error)
	}); ok {
		generate = prepared.prepareTitle(initial.Prompt)
	}
	modelCtx, stop := context.WithTimeout(s.supervisor.ctx, 20*time.Second)
	work := &titleWork{cancel: stop, placeholder: initial.Title}
	s.titleWork = work
	if !s.supervisor.launchWorker("automatic session title", func() {
		defer stop()
		defer func() {
			if value := recover(); value != nil {
				work.err = panicError("automatic session title", value)
			}
			s.supervisor.post(workerEnvelope{kind: workerTitle, title: work})
		}()
		work.title, _, work.err = generate(modelCtx)
	}) {
		stop()
		s.titleWork = nil
	}
}

func (s *Session) completeTitle(work *titleWork) {
	if work == nil || s.titleWork != work {
		return // An explicit rename invalidates even a same-value title.
	}
	s.titleWork = nil
	work.cancel()
	if work.err != nil {
		slog.Warn("generate session title", "root_id", s.id, "error", work.err)
		return
	}
	// Persistence has its own deadline, not the spent model-call deadline.
	ctx, cancel := context.WithTimeout(s.supervisor.ctx, 5*time.Second)
	defer cancel()
	changed, err := s.store.SetTitleIfContext(ctx, s.id, work.placeholder, work.title)
	if err == nil && changed {
		err = s.publishTitle(ctx, work.title)
	}
	if err != nil {
		slog.Warn("save generated session title", "root_id", s.id, "error", err)
	}
}

// publishTitle is shared with manual rename; callers commit before publishing.
func (s *Session) publishTitle(ctx context.Context, title string) error {
	s.notifyTitleChanged(s.id)
	payload, err := json.Marshal(SessionUpdateEvent{Title: title})
	if err != nil {
		return err
	}
	_, err = s.store.AppendRootEvent(ctx, s.id, "session.title.updated", sessionstore.RuntimePayload{
		Data: payload, MediaType: "application/json", Source: "session.title.updated",
	})
	return err
}

func (s *Session) finish(err error) {
	s.admitMu.Lock()
	s.stopping = true
	s.admitMu.Unlock()
	s.waitMu.Lock()
	s.err = err
	var receipts []*Receipt
	for _, waiting := range s.receipts {
		receipts = append(receipts, waiting...)
	}
	s.receipts = make(map[int64][]*Receipt)
	s.waitMu.Unlock()
	for _, receipt := range receipts {
		receipt.finish(Completion{Sequence: receipt.Sequence, Err: err})
	}
	close(s.done)
}

func panicError(kind string, value any) error {
	return fmt.Errorf("%s panic: %v\n%s", kind, value, debug.Stack())
}

func safeClose(kind string, closeFn func()) (err error) {
	defer func() {
		if value := recover(); value != nil {
			err = panicError(kind+" close", value)
		}
	}()
	closeFn()
	return nil
}
