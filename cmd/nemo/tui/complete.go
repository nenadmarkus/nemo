package tui

// complete.go: Tab file-path completion for the editor. Deliberately not
// gitignore-aware (the agent's find/ls tools already filter; completion
// is a convenience).

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const completeCap = 20

// fileCompleter implements terminal.Completer over the filesystem.
type fileCompleter struct{}

// Complete returns candidate suffixes for token: cwd entries for a bare
// token, directory contents when the token carries a path prefix (~
// expands to the home directory), and exit/quit for a first word.
func (fileCompleter) Complete(token string, first bool) []string {
	// First word: built-in commands (falling through to file completion
	// when none apply). Require len(token) >= 2 for "/compact" so typing
	// "/" still completes root filesystem paths.
	if first && len(token) >= 2 && strings.HasPrefix("/compact", token) && token != "/compact" {
		return []string{"/compact"[len(token):]}
	}
	if first && token != "" && !strings.Contains(token, "/") {
		var cands []string
		for _, cmd := range []string{"exit", "quit"} {
			if strings.HasPrefix(cmd, token) && cmd != token {
				cands = append(cands, cmd[len(token):])
			}
		}
		if len(cands) > 0 {
			return cands
		}
	}

	dir, prefix := ".", token
	if strings.HasPrefix(token, "~") {
		// "~" always expands against the current user's home (not ~otheruser).
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		rest := token[1:]
		if i := strings.LastIndex(rest, "/"); i >= 0 {
			dir, prefix = filepath.Join(home, rest[:i]), rest[i+1:]
		} else {
			dir, prefix = home, rest
		}
	} else if i := strings.LastIndex(token, "/"); i >= 0 {
		dir, prefix = token[:i], token[i+1:]
		if dir == "" {
			dir = "/"
		}
	}

	var dirs, files []string
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			// Candidates are the continuation beyond the typed prefix.
			suffix := name[len(prefix):]
			if e.IsDir() {
				dirs = append(dirs, suffix+"/")
			} else {
				files = append(files, suffix)
			}
		}
	}
	sort.Strings(dirs)
	sort.Strings(files)
	cands := append(dirs, files...)
	if token == "" {
		cands = append([]string{"./", "../"}, cands...)
	}
	if len(cands) > completeCap {
		cands = cands[:completeCap]
	}
	return cands
}
