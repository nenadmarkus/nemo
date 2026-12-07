package terminal

// complete.go: the completion hook the editor calls on Tab. The
// implementation lives in the app layer.

// Completer suggests completions for token, the run of non-space runes
// ending at the cursor; first reports that token begins the buffer.
// Candidates are suffixes to insert after token, in display order.
type Completer interface {
	Complete(token string, first bool) (candidates []string)
}
