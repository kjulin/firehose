package core

import "github.com/kjulin/firehose/internal/forge"

// unresolvedHumanThreads returns review threads opened by someone other than
// the bot that are still unresolved. They block approval.
func unresolvedHumanThreads(comments []forge.Comment, self string) []forge.Comment {
	seen := map[string]bool{}
	var out []forge.Comment
	for _, c := range comments {
		if c.System || !c.Resolvable || seen[c.ThreadID] {
			continue
		}
		seen[c.ThreadID] = true // a thread belongs to whoever opened it
		if c.Resolved || c.Author == self {
			continue
		}
		out = append(out, c)
	}
	return out
}
