package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/context-labs/whip/internal/agent"
	"github.com/context-labs/whip/internal/llm"
	"github.com/context-labs/whip/internal/protocol"
	"github.com/context-labs/whip/internal/rlm"
	"github.com/context-labs/whip/internal/session"
	"github.com/context-labs/whip/internal/tools"
)

type askResult struct {
	value any
	err   error
}

func askUser(node *AgentSession, ctx context.Context, arguments map[string]any) <-chan askResult {
	results := make(chan askResult, 1)
	go func() {
		value, err := node.host.Call(ctx, "user", "ask", arguments)
		results <- askResult{value: value, err: err}
	}()
	return results
}

func waitAsk(t *testing.T, results <-chan askResult) askResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("user.ask did not return")
		return askResult{}
	}
}

// waitQuestionEvent replays the root's events until one of kind arrives after
// the seq cursor and returns its decoded payload.
func waitQuestionEvent(t *testing.T, store *session.Store, rootID, kind string, after int64) (session.LifecycleEvent, int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		events, _, err := store.ReplayEvents(t.Context(), rootID, after, session.MaxEventReplay)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Kind != kind {
				continue
			}
			payload, err := store.ResolveRuntimeValue(t.Context(), rootID, event.Payload)
			if err != nil {
				t.Fatal(err)
			}
			var decoded session.LifecycleEvent
			if err := json.Unmarshal(payload, &decoded); err != nil {
				t.Fatal(err)
			}
			return decoded, event.Seq
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no %s event", kind)
	return session.LifecycleEvent{}, 0
}

func questionArguments(multiple bool) map[string]any {
	return map[string]any{
		"question": "Which database?",
		"options": []any{
			map[string]any{"label": "SQLite", "description": "embedded"},
			map[string]any{"label": "Postgres"},
		},
		"multiple": multiple,
	}
}

func TestUserAskRoundTripsThroughQuestionEvents(t *testing.T) {
	store, root, runtime := openRecursiveRuntime(t, llm.New("http://127.0.0.1:1", "key"), 1)
	node := runtime.rootNode

	results := askUser(node, t.Context(), questionArguments(false))
	pending, cursor := waitQuestionEvent(t, store, root.ID(), "question.pending", 0)
	if pending.AgentID != root.AgentID() || pending.QuestionID == "" || pending.Question != "Which database?" || pending.Multiple {
		t.Fatalf("question.pending = %+v", pending)
	}
	if len(pending.Options) != 2 || pending.Options[0] != (session.QuestionOption{Label: "SQLite", Description: "embedded"}) || pending.Options[1].Label != "Postgres" {
		t.Fatalf("options = %+v", pending.Options)
	}

	if _, err := node.host.Call(t.Context(), "user", "ask", questionArguments(false)); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Fatalf("second ask while one is open err = %v", err)
	}
	// A client that connects now missed question.pending: the snapshot lists it.
	if snapshot, err := root.Snapshot(t.Context()); err != nil || len(snapshot.Questions) != 1 || snapshot.Questions[0].QuestionID != pending.QuestionID || len(snapshot.Questions[0].Options) != 2 {
		t.Fatalf("snapshot questions = %+v, %v", snapshot.Questions, err)
	}
	for name, payload := range map[string]clientActionPayload{
		"repeated label": {ID: pending.QuestionID, Answer: []string{"SQLite", "SQLite"}},
		"two for single": {ID: pending.QuestionID, Answer: []string{"SQLite", "Postgres"}},
		"empty":          {ID: pending.QuestionID},
		"unknown id":     {ID: "question-missing", Answer: []string{"SQLite"}},
	} {
		if result := clientCommand(t, root, "tui", "bad-"+strings.ReplaceAll(name, " ", "-"), "question.answer", payload); result.Status != "failed" {
			t.Fatalf("%s: result = %+v", name, result)
		}
	}
	select {
	case result := <-results:
		t.Fatalf("rejected answers resolved the question: %+v", result)
	default:
	}

	if result := clientCommand(t, root, "tui", "answer-1", "question.answer", clientActionPayload{ID: pending.QuestionID, Answer: []string{"Postgres"}}); result.Status != "succeeded" || string(result.Result) != "{}" {
		t.Fatalf("answer result = %+v", result)
	}
	result := waitAsk(t, results)
	if result.err != nil {
		t.Fatal(result.err)
	}
	value := result.value.(map[string]any)
	if answer, _ := value["answer"].([]string); len(answer) != 1 || answer[0] != "Postgres" || value["dismissed"] != false {
		t.Fatalf("ask value = %#v", value)
	}
	answered, _ := waitQuestionEvent(t, store, root.ID(), "question.answered", cursor)
	if answered.QuestionID != pending.QuestionID || len(answered.Answer) != 1 || answered.Answer[0] != "Postgres" || answered.Dismissed {
		t.Fatalf("question.answered = %+v", answered)
	}
	if result := clientCommand(t, root, "tui", "answer-again", "question.answer", clientActionPayload{ID: pending.QuestionID, Answer: []string{"Postgres"}}); result.Status != "failed" || !strings.Contains(result.Error, "not open") {
		t.Fatalf("answering a settled question = %+v", result)
	}
	if snapshot, err := root.Snapshot(t.Context()); err != nil || len(snapshot.Questions) != 0 {
		t.Fatalf("settled question still in the snapshot: %+v, %v", snapshot.Questions, err)
	}

	// Multiple choice accepts several distinct labels.
	results = askUser(node, t.Context(), questionArguments(true))
	pending, _ = waitQuestionEvent(t, store, root.ID(), "question.pending", cursor)
	if !pending.Multiple {
		t.Fatalf("question.pending = %+v", pending)
	}
	if result := clientCommand(t, root, "tui", "answer-2", "question.answer", clientActionPayload{ID: pending.QuestionID, Answer: []string{"SQLite", "Postgres"}}); result.Status != "succeeded" {
		t.Fatalf("multiple answer = %+v", result)
	}
	if result := waitAsk(t, results); result.err != nil || len(result.value.(map[string]any)["answer"].([]string)) != 2 {
		t.Fatalf("multiple ask = %+v", result)
	}
}

func TestUserAskDismissAndCancelClose(t *testing.T) {
	store, root, runtime := openRecursiveRuntime(t, llm.New("http://127.0.0.1:1", "key"), 1)
	node := runtime.rootNode

	results := askUser(node, t.Context(), questionArguments(false))
	pending, cursor := waitQuestionEvent(t, store, root.ID(), "question.pending", 0)
	if result := clientCommand(t, root, "tui", "dismiss", "question.answer", clientActionPayload{ID: pending.QuestionID, Dismissed: true, Answer: []string{"ignored"}}); result.Status != "succeeded" || string(result.Result) != "{}" {
		t.Fatalf("dismiss result = %+v", result)
	}
	result := waitAsk(t, results)
	if result.err != nil {
		t.Fatal(result.err)
	}
	if value := result.value.(map[string]any); len(value["answer"].([]string)) != 0 || value["dismissed"] != true {
		t.Fatalf("dismissed value = %#v", value)
	}
	if answered, _ := waitQuestionEvent(t, store, root.ID(), "question.answered", cursor); !answered.Dismissed || len(answered.Answer) != 0 {
		t.Fatalf("question.answered = %+v", answered)
	}

	// Cancelling the turn closes the open question and returns ctx.Err().
	ctx, cancel := context.WithCancel(t.Context())
	results = askUser(node, ctx, questionArguments(false))
	pending, cursor = waitQuestionEvent(t, store, root.ID(), "question.pending", cursor)
	cancel()
	if result := waitAsk(t, results); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("cancelled ask err = %v", result.err)
	}
	closed, _ := waitQuestionEvent(t, store, root.ID(), "question.closed", cursor)
	if closed.QuestionID != pending.QuestionID || closed.Error != context.Canceled.Error() {
		t.Fatalf("question.closed = %+v", closed)
	}
	if result := clientCommand(t, root, "tui", "late", "question.answer", clientActionPayload{ID: pending.QuestionID, Answer: []string{"SQLite"}}); result.Status != "failed" {
		t.Fatalf("answering a closed question = %+v", result)
	}
	root.questions.mu.Lock()
	open := len(root.questions.pending)
	root.questions.mu.Unlock()
	if open != 0 {
		t.Fatalf("%d questions still registered", open)
	}
}

func TestUserAskIsRootOnlyAndValidatesArguments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { streamText(w, "done") }))
	defer server.Close()
	_, root, runtime := openRecursiveRuntime(t, llm.New(server.URL, "key"), 2)
	node := runtime.rootNode

	for name, arguments := range map[string]map[string]any{
		"missing question": {"options": questionArguments(false)["options"]},
		"one option":       {"question": "q", "options": []any{map[string]any{"label": "only"}}},
		"seven options":    {"question": "q", "options": []any{map[string]any{"label": "1"}, map[string]any{"label": "2"}, map[string]any{"label": "3"}, map[string]any{"label": "4"}, map[string]any{"label": "5"}, map[string]any{"label": "6"}, map[string]any{"label": "7"}}},
		"duplicate labels": {"question": "q", "options": []any{map[string]any{"label": "same"}, map[string]any{"label": "same"}}},
		"blank label":      {"question": "q", "options": []any{map[string]any{"label": " "}, map[string]any{"label": "ok"}}},
		"options not list": {"question": "q", "options": "SQLite, Postgres"},
	} {
		if _, err := node.host.Call(t.Context(), "user", "ask", arguments); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if _, err := node.host.Call(t.Context(), "user", "tell", questionArguments(false)); err == nil {
		t.Fatal("unknown user operation was accepted")
	}
	root.questions.mu.Lock()
	open := len(root.questions.pending)
	root.questions.mu.Unlock()
	if open != 0 {
		t.Fatalf("rejected asks left %d questions registered", open)
	}

	spawned, err := node.host.Call(t.Context(), "agents", "spawn", map[string]any{"name": "child", "prompt": "work"})
	if err != nil {
		t.Fatal(err)
	}
	childID := spawned.(map[string]any)["id"].(string)
	runtime.mu.RLock()
	child := runtime.agents[childID]
	runtime.mu.RUnlock()
	_, err = child.host.Call(t.Context(), "user", "ask", questionArguments(false))
	if err == nil || err.Error() != "only the root agent can ask the user; send your parent a message instead" {
		t.Fatalf("descendant ask err = %v", err)
	}
	waitAgentIdle(t, child)
}

func TestUserAskBatchRoundTrip(t *testing.T) {
	store, root, runtime := openRecursiveRuntime(t, llm.New("http://127.0.0.1:1", "key"), 1)
	node := runtime.rootNode

	batch := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which database?",
				"options": []any{
					map[string]any{"label": "SQLite", "recommended": true},
					map[string]any{"label": "Postgres"},
				},
			},
			map[string]any{
				"question": "Which features?",
				"options":  []any{map[string]any{"label": "Cache"}, map[string]any{"label": "Queue"}},
				"multiple": true,
			},
			map[string]any{
				"question": "Anything else?",
				"options":  []any{map[string]any{"label": "Yes"}, map[string]any{"label": "No"}},
			},
		},
	}
	results := askUser(node, t.Context(), batch)
	pending, cursor := waitQuestionEvent(t, store, root.ID(), "question.pending", 0)
	if len(pending.Questions) != 3 || !pending.Questions[0].Options[0].Recommended {
		t.Fatalf("question.pending = %+v", pending)
	}
	// Legacy flat fields mirror the first question for single-question clients.
	if pending.Question != "Which database?" || len(pending.Options) != 2 {
		t.Fatalf("legacy fields = %+v", pending)
	}

	// Wrong arity is rejected.
	wrong := clientActionPayload{ID: pending.QuestionID, Answers: []protocol.QuestionAnswerEntry{{Answer: []string{"SQLite"}}}}
	if result := clientCommand(t, root, "tui", "short", "question.answer", wrong); result.Status != "failed" {
		t.Fatalf("short answers = %+v", result)
	}

	// Answer: pick, skip, free text.
	payload := clientActionPayload{ID: pending.QuestionID, Answers: []protocol.QuestionAnswerEntry{
		{Answer: []string{"Postgres"}},
		{Dismissed: true},
		{Answer: []string{"redis, please"}},
	}}
	if result := clientCommand(t, root, "tui", "batch", "question.answer", payload); result.Status != "succeeded" {
		t.Fatalf("batch answer = %+v", result)
	}
	result := waitAsk(t, results)
	if result.err != nil {
		t.Fatal(result.err)
	}
	value := result.value.(map[string]any)
	answers, _ := value["answers"].([]any)
	if len(answers) != 3 || value["dismissed"] != false {
		t.Fatalf("batch value = %#v", value)
	}
	first := answers[0].(map[string]any)
	second := answers[1].(map[string]any)
	third := answers[2].(map[string]any)
	if a := first["answer"].([]string); len(a) != 1 || a[0] != "Postgres" {
		t.Fatalf("first = %#v", first)
	}
	if second["dismissed"] != true {
		t.Fatalf("second = %#v", second)
	}
	if a := third["answer"].([]string); len(a) != 1 || a[0] != "redis, please" {
		t.Fatalf("third = %#v", third)
	}

	answered, _ := waitQuestionEvent(t, store, root.ID(), "question.answered", cursor)
	if len(answered.Answers) != 3 || answered.Answers[0].Answer[0] != "Postgres" || !answered.Answers[1].Dismissed || answered.Answers[2].Answer[0] != "redis, please" {
		t.Fatalf("question.answered = %+v", answered)
	}
	// Legacy fields mirror the first answer.
	if len(answered.Answer) != 1 || answered.Answer[0] != "Postgres" {
		t.Fatalf("legacy answered = %+v", answered)
	}
}

func TestUserAskBatchValidatesArguments(t *testing.T) {
	_, _, runtime := openRecursiveRuntime(t, llm.New("http://127.0.0.1:1", "key"), 1)
	node := runtime.rootNode
	for name, batch := range map[string]map[string]any{
		"empty list": {"questions": []any{}},
		"two recommended": {"questions": []any{map[string]any{
			"question": "Pick",
			"options": []any{
				map[string]any{"label": "a", "recommended": true},
				map[string]any{"label": "b", "recommended": true},
			},
		}}},
	} {
		if _, err := node.host.Call(t.Context(), "user", "ask", batch); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
}

func TestUserAskRecordsAnswersAndDismissalsAcrossTurns(t *testing.T) {
	var mu sync.Mutex
	var requests []llm.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		call := len(requests)
		requests = append(requests, req)
		mu.Unlock()
		if call == 0 {
			// Assign without printing or returning: the cell result carries no answers.
			streamToolCall(w, "ask-1", `ans = user.ask(questions=[{"question": "Which database?", "options": [{"label": "SQLite"}, {"label": "Postgres"}]}, {"question": "Use Docker?", "options": [{"label": "Yes"}, {"label": "No"}]}, {"question": "Cache choice?", "options": [{"label": "None"}, {"label": "Redis"}]}])`)
			return
		}
		streamText(w, "recorded")
	}))
	defer server.Close()

	store, root, runtime := openRecursiveRuntime(t, llm.New(server.URL, "key"), 1)
	receipt, err := root.Submit(t.Context(), "Set up the service")
	if err != nil {
		t.Fatal(err)
	}
	pending, _ := waitQuestionEvent(t, store, root.ID(), "question.pending", 0)
	answer := clientActionPayload{
		ID: pending.QuestionID,
		Answers: []protocol.QuestionAnswerEntry{
			{Answer: []string{"Postgres"}},
			{Dismissed: true},
			{Answer: []string{"redis, please"}},
		},
	}
	if result := clientCommand(t, root, "tui", "answer-record", "question.answer", answer); result.Status != "succeeded" {
		t.Fatalf("answer result = %+v", result)
	}
	completion, err := receipt.Wait(t.Context())
	if err != nil || completion.Err != nil || completion.Output != "recorded" {
		t.Fatalf("turn completion = %+v, %v", completion, err)
	}

	mu.Lock()
	if len(requests) != 2 {
		mu.Unlock()
		t.Fatalf("provider requests = %d, want 2", len(requests))
	}
	second := requests[1].Messages
	mu.Unlock()
	// Strip the trailing ephemeral system notice added per outbound request.
	if len(second) > 0 && second[len(second)-1].Role == "system" {
		second = second[:len(second)-1]
	}
	if len(second) < 2 || second[len(second)-2].Role != "tool" {
		t.Fatalf("expected recorded answer immediately after tool result, got tail %+v", second[max(0, len(second)-3):])
	}
	recorded := second[len(second)-1]
	if !llm.IsUserAskAnswer(recorded) {
		t.Fatalf("expected unauthored user.ask answer message, got %+v", recorded)
	}
	for _, want := range []string{
		pending.QuestionID,
		`"Which database?": "Postgres"`,
		`"Use Docker?": declined/dismissed by user (no answer provided)`,
		`"Cache choice?": "redis, please"`,
	} {
		if !strings.Contains(recorded.Content, want) {
			t.Fatalf("recorded message %q missing %q", recorded.Content, want)
		}
	}

	recalled, err := store.UserHistoryContext(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range recalled {
		if strings.HasPrefix(item, llm.UserAskAnswerPrefix) {
			t.Fatalf("user.ask record leaked into UserHistory: %q", item)
		}
	}
	searchResult := historyCall(t, runtime.rootNode.host, "search", map[string]any{"query": "redis, please"})
	if matches := searchResult["matches"].([]map[string]any); len(matches) != 1 {
		t.Fatalf("context.search matches for recorded answer = %+v", searchResult)
	}

	_, loaded, err := store.Load(root.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(loaded[len(loaded)-2].Content, `"Use Docker?": declined/dismissed by user (no answer provided)`) {
		t.Fatalf("loaded transcript missing recorded answer: %+v", loaded)
	}
	for i := range 5 {
		loaded = append(loaded,
			llm.Message{Role: "user", Content: "follow-up " + string(rune('a'+i)), Authored: true},
			llm.Message{Role: "assistant", Content: "reply " + string(rune('a'+i))},
		)
	}
	restarted, err := NewRecursiveRuntime(RecursiveRuntimeOptions{
		Agent:   agent.NewRuntime(llm.New(server.URL, "key"), "model", 1024, "system", tools.NewServices()),
		History: loaded, Limits: rlm.DefaultLimits(), KernelCommand: recursiveKernelCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	found := false
	for _, msg := range restarted.rootNode.agent.MessagesSnapshot() {
		if llm.IsUserAskAnswer(msg) && strings.Contains(msg.Content, `"Which database?": "Postgres"`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("restarted runtime lost user.ask answer past recent window: %+v", restarted.rootNode.agent.MessagesSnapshot())
	}
}

func TestUserAskFlushesPendingAnswersOnCancelAfterToolResult(t *testing.T) {
	ag := agent.NewRuntime(llm.New("http://127.0.0.1:1", "key"), "model", 1024, "system", tools.NewServices())
	defer ag.Services.Close()
	node := &AgentSession{agent: ag}
	node.recordTranscriptMessage(llm.Message{Role: "user", Content: "ask me", Authored: true})
	node.recordTranscriptMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c1"}}})
	node.recordTranscriptMessage(llm.Message{Role: "tool", ToolCallID: "c1", Name: "rlm_exec", Content: "{}"})
	ag.ReplaceHistory(append([]llm.Message(nil), node.turn.Messages...))
	node.recordQuestionAnswer("question-cancel",
		[]session.QuestionSet{{Question: "Proceed?"}},
		[]session.QuestionResult{{Dismissed: true}},
	)

	node.flushPendingAnswers()
	if len(node.turn.Messages) != 4 || !llm.IsUserAskAnswer(node.turn.Messages[3]) || node.turn.Messages[3].RawSequence != 4 {
		t.Fatalf("turn.Messages after flush = %+v", node.turn.Messages)
	}
	live := ag.MessagesSnapshot()
	if len(live) != 5 || !llm.IsUserAskAnswer(live[4]) || live[4].RawSequence != 4 {
		t.Fatalf("agent.Messages after flush = %+v", live)
	}

	// Non-tool tail must not accept an out-of-order flushed answer.
	node.recordQuestionAnswer("question-skip",
		[]session.QuestionSet{{Question: "Ignored?"}},
		[]session.QuestionResult{{Answer: []string{"yes"}}},
	)
	node.recordTranscriptMessage(llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c2"}}})
	ag.ReplaceHistory(append([]llm.Message(nil), node.turn.Messages...))
	node.flushPendingAnswers()
	if len(node.turn.Messages) != 5 {
		t.Fatalf("flushed answer inserted after assistant tool_calls: %+v", node.turn.Messages)
	}
}

func TestUserAskFormatEscapesAndSingleDismissal(t *testing.T) {
	single := formatQuestionAnswerRecord("question-1",
		[]session.QuestionSet{{Question: "Which DB?"}},
		[]session.QuestionResult{{Answer: []string{"SQLite", "Postgres"}}},
	)
	if !strings.Contains(single, `1. "Which DB?": "SQLite", "Postgres"`) {
		t.Fatalf("multi-select record = %q", single)
	}
	escaped := formatQuestionAnswerRecord("question-2",
		[]session.QuestionSet{{Question: "Notes\n\"quoted\"?"}},
		[]session.QuestionResult{{Answer: []string{"line1\n\"line2\""}}},
	)
	if !strings.Contains(escaped, `1. "Notes\n\"quoted\"?": "line1\n\"line2\""`) {
		t.Fatalf("escaped record = %q", escaped)
	}
	dismissed := formatQuestionAnswerRecord("question-3",
		[]session.QuestionSet{{Question: "Deploy now?"}},
		[]session.QuestionResult{{Dismissed: true}},
	)
	if !strings.Contains(dismissed, `1. "Deploy now?": declined/dismissed by user (no answer provided)`) {
		t.Fatalf("dismissed record = %q", dismissed)
	}
}
