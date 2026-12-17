package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hunbow-n/ithildin/internal/vault"
)

// resumeSessionID returns the session id of `--resume ID`, `--resume=ID` or
// `-r ID`, or "" when the arguments do not name one.
func resumeSessionID(args []string) string {
	for i, arg := range args {
		if arg == "--" {
			return ""
		}
		var id string
		switch {
		case strings.HasPrefix(arg, "--resume="):
			id = strings.TrimPrefix(arg, "--resume=")
		case (arg == "--resume" || arg == "-r") && i+1 < len(args):
			id = args[i+1]
		default:
			continue
		}
		if id == "" || strings.Trim(id, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			return ""
		}
		return id
	}
	return ""
}

// bringClaudeSession makes `claude --resume ID` work after an account
// switch: when the active account has no transcript ID, the newest copy from
// another account's (or the pre-account ~/.claude) projects folder is copied
// in under the same project folder. The source stays where it was and an
// existing transcript is never rewritten. It returns where the copy came
// from, or "" when nothing was copied.
func bringClaudeSession(dir, id string, sources []string) (string, error) {
	if id == "" {
		return "", nil
	}
	if found, _ := filepath.Glob(filepath.Join(dir, "projects", "*", id+".jsonl")); len(found) > 0 {
		return "", nil
	}
	var newest string
	var newestTime int64
	for _, src := range sources {
		if filepath.Clean(src) == filepath.Clean(dir) {
			continue
		}
		found, _ := filepath.Glob(filepath.Join(src, "projects", "*", id+".jsonl"))
		for _, path := range found {
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			if t := info.ModTime().UnixNano(); newest == "" || t > newestTime {
				newest, newestTime = path, t
			}
		}
	}
	if newest == "" {
		return "", nil
	}
	project := filepath.Base(filepath.Dir(newest))
	projects := filepath.Join(dir, "projects")
	if err := os.MkdirAll(projects, 0o700); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(projects)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.MkdirAll(project, 0o700); err != nil {
		return "", err
	}
	rel := filepath.Join(project, id+".jsonl")
	in, err := os.Open(newest)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", nil
		}
		return "", err
	}
	_, copyErr := io.Copy(out, in)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		root.Remove(rel)
		return "", fmt.Errorf("copy Claude session %s: %w", id, err)
	}
	return newest, nil
}

// claudeSessionSources lists every Claude config folder a session may sit in.
func claudeSessionSources(profilesDir, home string) []string {
	sources, _ := filepath.Glob(filepath.Join(profilesDir, "*", "config"))
	if home != "" {
		sources = append(sources, filepath.Join(home, ".claude"))
	}
	return sources
}

// bringActiveClaudeSession copies a resumed chat from another account into dir
// when missing, and prints where it came from.
func bringActiveClaudeSession(dir string, args []string) error {
	home, _ := os.UserHomeDir()
	from, err := bringClaudeSession(dir, resumeSessionID(args), claudeSessionSources(vault.ClaudeProfilesDir(vault.Dir()), home))
	if err != nil {
		return err
	}
	if from != "" {
		fmt.Fprintf(os.Stderr, "Copied this chat from %s into the active account.\n", from)
	}
	return nil
}
