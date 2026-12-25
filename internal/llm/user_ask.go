package llm

import "strings"

// UserAskAnswerPrefix opens the unauthored user-role message that durably
// records completed user.ask answers and dismissals.
const UserAskAnswerPrefix = "User answers (user.ask "

// IsUserAskAnswer reports whether m is a runtime-recorded user.ask answer
// message rather than human-typed input.
func IsUserAskAnswer(m Message) bool {
	return m.Role == "user" && !m.Authored && strings.HasPrefix(m.Content, UserAskAnswerPrefix)
}
