package rlm

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/context-labs/whip/internal/llm"
)

const (
	maxSummaryBytes        = 8 << 10
	maxFocusedMessageBytes = 8 << 10
	maxUserAskHistoryBytes = 4 << 10
)

type ContextHandle struct {
	ReferenceID string `json:"reference_id"`
	Size        int64  `json:"size"`
	Source      string `json:"source"`
}

// Identity tells a node who it is, how to address its parent, and how its
// parent hears from it. Every node receives one; the root's says so.
type Identity struct {
	AgentID    string
	Name       string
	ParentID   string
	ParentName string
	Depth      int
	Report     string // spawn report mode: "" or "notice", "inline", "message"
}

// IdentityBlock renders the identity appended to a node's system prompt.
func IdentityBlock(identity Identity) string {
	if identity.AgentID == "" {
		return ""
	}
	if identity.ParentID == "" {
		return fmt.Sprintf("\n\nIdentity: root agent (id %s, name %q).", identity.AgentID, identity.Name)
	}
	report := "When your turn ends your parent gets an agent.completed notice with a 160-byte preview of your last text (plus an evidence handle to the rest when it is longer); answer with messages.send(recipient=\"parent\", ...) only when the task needs more than that."
	switch identity.Report {
	case "inline":
		report = "When your turn ends your parent gets a notice carrying up to 4 KiB of your last text; put your answer in that final text and do not also send it as a message."
	case "message":
		report = "Your parent gets no completion notice when you succeed; it hears from you only through messages.send(recipient=\"parent\", ...), so always send your answer."
	}
	return fmt.Sprintf("\n\nIdentity: agent %q (id %s), depth %d; parent %q (id %s). %s",
		identity.Name, identity.AgentID, identity.Depth, identity.ParentName, identity.ParentID, report)
}

// FocusedHistory keeps at most four recent regular user/assistant exchanges,
// one bounded compaction summary, and bounded user.ask answer records that fell
// past the recent window after that summary. Tool payloads and older corpus
// text stay behind context.history() and context.search().
func FocusedHistory(history []llm.Message) []llm.Message {
	var summary *llm.Message
	var turns []llm.Message
	summaryTurnPos := 0
	regularCount := 0
	for _, message := range history {
		if message.Role == "system" && strings.HasPrefix(message.Content, "Summary of the conversation so far:") {
			snapshot := message
			snapshot.Content = boundedContent(snapshot.Content, maxSummaryBytes)
			summary = &snapshot
			summaryTurnPos = len(turns)
		}
		if message.Role == "user" || (message.Role == "assistant" && len(message.ToolCalls) == 0) {
			snapshot := message
			snapshot.Content = boundedContent(snapshot.Content, maxFocusedMessageBytes)
			turns = append(turns, snapshot)
			if !llm.IsUserAskAnswer(snapshot) {
				regularCount++
			}
		}
	}
	cutoff := 0
	if regularCount > 8 {
		keptRegular := 0
		for i := len(turns) - 1; i >= 0; i-- {
			if !llm.IsUserAskAnswer(turns[i]) {
				keptRegular++
				if keptRegular == 8 {
					cutoff = i
					break
				}
			}
		}
	}
	// Align the window start to a regular user message so the first non-system
	// message sent to providers like Anthropic is always role "user" and a
	// user.ask record never splits an exchange.
	for cutoff < len(turns) && (turns[cutoff].Role != "user" || llm.IsUserAskAnswer(turns[cutoff])) {
		cutoff++
	}
	var preservedAnswers []llm.Message
	if summaryTurnPos < cutoff {
		preservedAnswers = selectUserAskAnswers(turns[summaryTurnPos:cutoff], maxUserAskHistoryBytes)
	}
	kept := turns[cutoff:]
	result := make([]llm.Message, 0, 1+len(preservedAnswers)+len(kept))
	if summary != nil {
		result = append(result, *summary)
	}
	result = append(result, preservedAnswers...)
	return append(result, kept...)
}

func selectUserAskAnswers(dropped []llm.Message, limit int) []llm.Message {
	var selected []llm.Message
	used := 0
	for i := len(dropped) - 1; i >= 0; i-- {
		if !llm.IsUserAskAnswer(dropped[i]) {
			continue
		}
		msg := dropped[i]
		if len(selected) == 0 && len(msg.Content) > limit {
			msg.Content = boundedContent(msg.Content, limit)
			return []llm.Message{msg}
		}
		if used+len(msg.Content) > limit {
			break
		}
		used += len(msg.Content)
		selected = append(selected, msg)
	}
	slices.Reverse(selected)
	return selected
}

func boundedContent(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	const marker = "\n... [retrieve the original with context.history() or context.search()] ...\n"
	head := (limit - len(marker)) * 2 / 3
	tail := limit - len(marker) - head
	for head > 0 && !utf8.RuneStart(value[head]) {
		head--
	}
	start := len(value) - tail
	for start < len(value) && !utf8.RuneStart(value[start]) {
		start++
	}
	return value[:head] + marker + value[start:]
}
