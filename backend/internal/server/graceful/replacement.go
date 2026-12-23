package graceful

import (
	"fmt"
	"os"
)

// A config-only reload or a symlink switch must never install a stale backup.
// Only the updater's rename of the active worker to .backup qualifies.
type binaryReplacement struct {
	path                string
	previous, candidate os.FileInfo
}

func detectReplacement(path string, running os.FileInfo) *binaryReplacement {
	previous, err := os.Lstat(path + ".backup")
	if err != nil || !previous.Mode().IsRegular() || running == nil || !os.SameFile(previous, running) {
		return nil
	}
	candidate, err := os.Lstat(path)
	if err != nil || !candidate.Mode().IsRegular() || os.SameFile(previous, candidate) {
		return nil
	}
	return &binaryReplacement{path, previous, candidate}
}

func (r *binaryReplacement) restore() error {
	// Recheck both identities after startup. A later replacement or a manual
	// rollback during the readiness window takes precedence.
	current := detectReplacement(r.path, r.previous)
	if current == nil || !os.SameFile(current.candidate, r.candidate) {
		return fmt.Errorf("binary or backup changed during reload of %s", r.path)
	}
	return os.Rename(r.path+".backup", r.path)
}
