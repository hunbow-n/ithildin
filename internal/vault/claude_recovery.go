package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LatestClaudeSessionBackup returns the newest completed backup's projects
// directory. An empty path with no error means there is no usable backup.
func LatestClaudeSessionBackup(dir string) (string, error) {
	base := filepath.Join(dir, "claude-recovery")
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var projects string
	var newest time.Time
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "reset-") {
			continue
		}
		folder := filepath.Join(base, entry.Name())
		marker, err := os.Lstat(filepath.Join(folder, "ready"))
		if err != nil || !marker.Mode().IsRegular() || !marker.ModTime().After(newest) {
			continue
		}
		candidate := filepath.Join(folder, "projects")
		info, err := os.Lstat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		projects, newest = candidate, marker.ModTime()
	}
	return projects, nil
}
