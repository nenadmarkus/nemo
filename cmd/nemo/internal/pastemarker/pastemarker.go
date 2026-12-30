// Package pastemarker formats and parses the prompt marker written when large
// pasted text is spilled to a temp file for the model's read tool.
package pastemarker

import (
	"fmt"
	"regexp"
)

// Pattern matches the file marker written into prompts and TUI history.
var Pattern = regexp.MustCompile(`\[pasted text saved to (.+?) \((\d+) lines, (\d+) bytes\); read it with the read tool\]`)

// Format builds the prompt marker pointing the model at a saved paste file.
func Format(path string, lines, bytes int) string {
	return fmt.Sprintf("[pasted text saved to %s (%d lines, %d bytes); read it with the read tool]",
		path, lines, bytes)
}
