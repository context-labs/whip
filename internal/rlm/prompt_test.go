package rlm

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/context-labs/whip/internal/llm"
)

func TestFocusedHistoryBoundsSummaryAndRecentExchanges(t *testing.T) {
	history := []llm.Message{{Role: "system", Content: "original"}, {Role: "system", Content: "Summary of the conversation so far:\n\n" + strings.Repeat("s", maxSummaryBytes)}}
	for index := range 6 {
		history = append(history,
			llm.Message{Role: "user", Content: string(rune('a' + index))},
			llm.Message{Role: "assistant", Content: string(rune('A' + index))},
			llm.Message{Role: "tool", Content: strings.Repeat("corpus", 10_000)},
		)
	}
	focused := FocusedHistory(history)
	if len(focused) != 9 {
		t.Fatalf("focused messages = %d, want summary + four exchanges", len(focused))
	}
	if len(focused[0].Content) != maxSummaryBytes {
		t.Fatalf("summary bytes = %d", len(focused[0].Content))
	}
	if focused[1].Content != "c" || focused[len(focused)-1].Content != "F" {
		t.Fatalf("recent range = %q ... %q", focused[1].Content, focused[len(focused)-1].Content)
	}
	history = append(history, llm.Message{Role: "user", Content: strings.Repeat("界", maxFocusedMessageBytes)})
	focused = FocusedHistory(history)
	if content := focused[len(focused)-1].Content; len(content) > maxFocusedMessageBytes || !utf8.ValidString(content) || !strings.Contains(content, "context.history()") {
		t.Fatalf("oversized focused content was not bounded safely: bytes=%d", len(content))
	}
}

func TestRuntimeGuideReferencesHandleWithoutInliningCorpus(t *testing.T) {
	prompt, err := RuntimeGuide(EngineStarlark, ModuleNames(), nil, nil, "/workspace", &ContextHandle{ReferenceID: "ref-history", Size: 1 << 20, Source: "history"})
	if err != nil {
		t.Fatal(err)
	}
	for _, contract := range []string{"ref-history", "rlm_exec", `context.search(handle="...", query="...")`, `models.batch(prompts=[...]`, `messages.complete(ids=[...])`, `mcp.call(server="..."`} {
		if !strings.Contains(prompt, contract) {
			t.Fatalf("prompt is missing %q: %q", contract, prompt)
		}
	}
	for _, removed := range []string{"answer.submit", "agents.await", "agents.steer", "messages.receive"} {
		if strings.Contains(prompt, removed) {
			t.Fatalf("prompt still advertises removed operation %q", removed)
		}
	}
	if strings.Contains(prompt, strings.Repeat("x", 100)) {
		t.Fatalf("prompt = %q", prompt)
	}
}

func TestFocusedHistoryRetainsUserAskAnswersPastWindow(t *testing.T) {
	preSummary := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "pre):\n1. \"Old?\": \"ignored\""}
	summary := llm.Message{Role: "system", Content: "Summary of the conversation so far:\n\nprior"}
	firstAnswer := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "q1):\n1. \"DB?\": \"Postgres\""}
	mimicAuthored := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "spoof):\n1. \"Fake?\": \"nope\"", Authored: true}
	secondAnswer := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "q2):\n1. \"Docker?\": declined/dismissed by user (no answer provided)"}

	history := []llm.Message{
		{Role: "system", Content: "original"},
		preSummary,
		summary,
		firstAnswer,
		mimicAuthored,
		secondAnswer,
	}
	for index := range 5 {
		history = append(history,
			llm.Message{Role: "user", Content: string(rune('a' + index)), Authored: true},
			llm.Message{Role: "assistant", Content: string(rune('A' + index))},
		)
	}
	focused := FocusedHistory(history)
	if len(focused) != 11 {
		t.Fatalf("focused length = %d, want summary + 2 preserved answers + 8 recent messages: %+v", len(focused), focused)
	}
	if focused[0].Content != summary.Content || focused[1].Content != firstAnswer.Content || focused[2].Content != secondAnswer.Content {
		t.Fatalf("preserved order = %+v", focused[:4])
	}
	if focused[3].Content != "b" || focused[len(focused)-1].Content != "E" {
		t.Fatalf("recent tail = %q ... %q", focused[3].Content, focused[len(focused)-1].Content)
	}

	// Enforce contiguous newest-first byte cap across dropped answers.
	old := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "old):\n" + strings.Repeat("o", 2500)}
	mid := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "mid):\n" + strings.Repeat("m", 2500)}
	recent := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "new):\n" + strings.Repeat("n", 1000)}
	bounded := []llm.Message{{Role: "system", Content: "sys"}, old, mid, recent}
	for range 5 {
		bounded = append(bounded, llm.Message{Role: "user", Content: "u"}, llm.Message{Role: "assistant", Content: "a"})
	}
	got := FocusedHistory(bounded)
	if len(got) != 10 || got[0].Content != mid.Content || got[1].Content != recent.Content {
		t.Fatalf("bounded preserved answers = %d, want mid + recent", len(got)-8)
	}

	// A single oversized record past the window is truncated safely to limit.
	huge := llm.Message{Role: "user", Content: llm.UserAskAnswerPrefix + "huge):\n" + strings.Repeat("界", maxUserAskHistoryBytes)}
	single := []llm.Message{{Role: "system", Content: "sys"}, huge}
	for range 5 {
		single = append(single, llm.Message{Role: "user", Content: "u"}, llm.Message{Role: "assistant", Content: "a"})
	}
	got = FocusedHistory(single)
	if len(got) != 9 || len(got[0].Content) > maxUserAskHistoryBytes || !utf8.ValidString(got[0].Content) {
		t.Fatalf("oversized preserved answer not bounded safely: len=%d bytes=%d", len(got), len(got[0].Content))
	}

	// A user.ask answer inside the recent 4-exchange window must not consume
	// exchange quota or shift the window start onto an assistant message.
	inWindow := []llm.Message{
		{Role: "system", Content: "sys"},
		{Role: "system", Content: "Summary of the conversation so far:\n\nprior"},
		{Role: "user", Content: "U1", Authored: true}, {Role: "assistant", Content: "A1"},
		{Role: "user", Content: "U2", Authored: true}, {Role: "assistant", Content: "A2"},
		{Role: "user", Content: "U3", Authored: true},
		{Role: "user", Content: llm.UserAskAnswerPrefix + "q3):\n1. \"DB?\": \"Postgres\""},
		{Role: "assistant", Content: "A3"},
		{Role: "user", Content: "U4", Authored: true}, {Role: "assistant", Content: "A4"},
		{Role: "user", Content: "U5", Authored: true}, {Role: "assistant", Content: "A5"},
	}
	got = FocusedHistory(inWindow)
	if len(got) != 10 {
		t.Fatalf("in-window user.ask length = %d, want summary + 4 exchanges + user.ask: %+v", len(got), got)
	}
	if got[1].Role != "user" || got[1].Content != "U2" || got[len(got)-1].Content != "A5" {
		t.Fatalf("window must open on regular user U2 and end on A5, got %+v", got[1:])
	}
	if !llm.IsUserAskAnswer(got[4]) {
		t.Fatalf("expected user.ask record preserved in exchange 3, got %+v", got)
	}
	// Leading assistant messages before the first regular user message are dropped.
	odd := []llm.Message{
		{Role: "user", Content: "U1", Authored: true}, {Role: "assistant", Content: "A1"},
		{Role: "user", Content: "U2", Authored: true}, {Role: "assistant", Content: "A2"},
		{Role: "user", Content: "U3", Authored: true}, {Role: "assistant", Content: "A3"},
		{Role: "user", Content: "U4", Authored: true}, {Role: "assistant", Content: "A4"},
		{Role: "user", Content: "U5", Authored: true},
	}
	got = FocusedHistory(odd)
	if len(got) != 7 || got[0].Role != "user" || got[0].Content != "U2" {
		t.Fatalf("odd history must open on user U2, got %+v", got)
	}
}
