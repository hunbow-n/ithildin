package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

func lockClaudeMaintenance() (*os.File, error) {
	return lockClaudeProfile(syscall.LOCK_EX, "close running Claude sessions before switching profiles or changing the installation")
}

func lockClaudeSession() (*os.File, error) {
	return lockClaudeProfile(syscall.LOCK_SH, "a profile switch or an older Claude launcher is holding the profile lock")
}

func lockClaudeProfile(mode int, busy string) (*os.File, error) {
	lock, err := os.OpenFile(filepath.Join(vault.Dir(), "claude-switch.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), mode|syscall.LOCK_NB); err != nil {
		lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New(busy)
		}
		return nil, fmt.Errorf("lock Claude profile: %w", err)
	}
	return lock, nil
}

func shareClaudeProfileLock(lock *os.File, name string) error {
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("prepare the Claude session lock: %w", err)
	}
	// flock may release the exclusive lock before acquiring the shared lock.
	active, err := readActiveClaudeProfile()
	if err != nil {
		return err
	}
	if active != name {
		return errors.New("the active Claude profile changed before launch")
	}
	return nil
}

func reinstallClaude(c *client) error {
	lock, err := lockClaudeMaintenance()
	if err != nil {
		return err
	}
	defer lock.Close()
	fmt.Fprintln(os.Stderr, "This will uninstall the detected Claude Desktop and Claude Code installations and move the global Claude data to a recovery folder.")
	fmt.Fprintln(os.Stderr, "Ithildin will keep an archive and a separate copy of the session files. Type REINSTALL to continue:")
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil || strings.TrimSpace(answer) != "REINSTALL" {
		return errors.New("Claude reinstall cancelled")
	}
	// Without Tunlock on this Mac the reinstall runs on the normal network.
	if _, err := os.Stat(tunlockCLI); errors.Is(err, fs.ErrNotExist) {
		return reinstallClaudeUnderTunlock(c, nil)
	}
	effective, err := configValues(tunlockCLI, installedTunlockConfig)
	if err != nil {
		return err
	}
	return reinstallClaudeUnderTunlock(c, &effective)
}

// reinstallClaudeUnderTunlock reinstalls Claude Code; with a nil effective
// configuration (a direct profile, or no Tunlock) it does not use Tunlock.
func reinstallClaudeUnderTunlock(c *client, effective *tunlock.EffectiveConfig) error {
	if err := requireClaudeClosed(); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	brew, err := exec.LookPath("brew")
	if err != nil {
		return errors.New("Homebrew is required to reinstall Claude Code on this Mac")
	}
	if err := runUnderTunlock(effective, "/usr/bin/true"); err != nil {
		return fmt.Errorf("verify Tunlock before reinstalling: %w", err)
	}
	plan, err := findClaudeInstalls(home, brew)
	if err != nil {
		return err
	}
	var report chats.Report
	if err := c.do(http.MethodPost, "/api/chats/sync", nil, &report); err != nil {
		return fmt.Errorf("sync chat archive: %w", err)
	}
	if len(report.Errors) != 0 {
		return fmt.Errorf("chat import reported errors; first error: %s", report.Errors[0])
	}

	recoveryRoot := filepath.Join(vault.Dir(), "claude-recovery")
	if err := os.MkdirAll(recoveryRoot, 0o700); err != nil {
		return err
	}
	recovery, err := os.MkdirTemp(recoveryRoot, "reset-")
	if err != nil {
		return err
	}
	count, err := copyClaudeSessions(filepath.Join(home, ".claude", "projects"), filepath.Join(recovery, "projects"))
	if err != nil {
		return fmt.Errorf("back up Claude sessions: %w", err)
	}
	// Only a complete, nonempty copy can replace the last restorable backup.
	if count > 0 {
		if err := os.WriteFile(filepath.Join(recovery, "ready"), nil, 0o600); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "Saved %d session files in %s\n", count, recovery)

	if err := requireClaudeClosed(); err != nil {
		return err
	}
	// ~/.claude.json stays with only its MCP servers, so their connections
	// survive the reinstall. They are read first: an uninstaller may remove
	// the file, and then they are written back.
	global := agents.Env{Home: home}
	servers, err := global.GlobalClaudeMCPServers()
	if err != nil {
		return err
	}
	for _, command := range plan.commands {
		if err := command.Run(); err != nil {
			return fmt.Errorf("could not uninstall %s: %w", filepath.Base(command.Path), err)
		}
	}
	for _, old := range plan.paths {
		if _, err := os.Lstat(old.path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Rename(old.path, filepath.Join(recovery, old.name)); err != nil {
			return fmt.Errorf("move %s to recovery: %w", old.path, err)
		}
	}
	if err := errors.Join(global.TrimGlobalClaude(), global.RestoreGlobalClaudeMCP(servers)); err != nil {
		return fmt.Errorf("keep MCP servers in ~/.claude.json: %w", err)
	}
	if _, err := exec.LookPath("claude"); err == nil {
		return errors.New("another Claude executable still exists on PATH; use its own installer to remove it before reinstalling")
	} else if !errors.Is(err, exec.ErrNotFound) {
		return err
	}
	if err := runUnderTunlock(effective, brew, "install", "--cask", "claude-code"); err != nil {
		return fmt.Errorf("reinstall Claude Code: %w (sessions are in %s)", err, recovery)
	}
	if _, err := exec.LookPath("claude"); err != nil {
		return fmt.Errorf("reinstalled CLI is not on PATH: %w", err)
	}
	fmt.Fprintln(os.Stderr, "Claude Code was reinstalled. Restore sessions only if you want to resume an old chat.")
	return nil
}

type claudeMove struct{ path, name string }
type claudeInstallPlan struct {
	commands []*exec.Cmd
	paths    []claudeMove
}

func findClaudeInstalls(home, brew string) (claudeInstallPlan, error) {
	var plan claudeInstallPlan
	installed, err := exec.Command(brew, "list", "--cask", "-1").Output()
	if err != nil {
		return plan, fmt.Errorf("list Homebrew casks: %w", err)
	}
	brewCLI := false
	for _, name := range strings.Fields(string(installed)) {
		switch name {
		case "claude-code", "claude-code@latest":
			plan.commands = append(plan.commands, maintenanceCommand(brew, "uninstall", "--cask", name))
			brewCLI = true
		case "claude":
			plan.commands = append(plan.commands, maintenanceCommand(brew, "uninstall", "--cask", name))
		}
	}

	nativeBin := filepath.Join(home, ".local", "bin", "claude")
	npmScanned := map[string]bool{}
	dirs := filepath.SplitList(os.Getenv("PATH"))
	nvm, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin"))
	if err != nil {
		return plan, err
	}
	dirs = append(dirs, nvm...)
	for _, dir := range dirs {
		bin := filepath.Join(dir, "claude")
		real, err := filepath.EvalSymlinks(bin)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return plan, err
		}
		switch {
		case bin == nativeBin, strings.HasPrefix(real, filepath.Join(home, ".local", "share", "claude")+string(os.PathSeparator)):
			if bin != nativeBin && !npmScanned[bin] {
				plan.paths = append(plan.paths, claudeMove{bin, fmt.Sprintf("claude-native-link-%d", len(plan.paths))})
				npmScanned[bin] = true
			}
		case strings.Contains(real, "/node_modules/@anthropic-ai/claude-code/"):
			if npmScanned[bin] {
				continue
			}
			npmScanned[bin] = true
			npm := filepath.Join(dir, "npm")
			if _, err := os.Stat(npm); err != nil {
				return plan, fmt.Errorf("could not find the npm used by %s: %w", bin, err)
			}
			command := maintenanceCommand(npm, "uninstall", "-g", "@anthropic-ai/claude-code")
			command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			plan.commands = append(plan.commands, command)
		case brewCLI && (dir == "/opt/homebrew/bin" || dir == "/usr/local/bin"):
			// The cask owns its standard launcher.
		default:
			return plan, fmt.Errorf("Claude executable %s has an unrecognized installer; uninstall it with its own installer first", bin)
		}
	}
	plan.paths = append(plan.paths,
		claudeMove{nativeBin, "claude-native-bin"},
		claudeMove{filepath.Join(home, ".local", "share", "claude"), "claude-native-versions"},
		claudeMove{"/Applications/Claude.app", "Claude-system.app"},
		claudeMove{filepath.Join(home, "Applications", "Claude.app"), "Claude-user.app"},
		claudeMove{filepath.Join(home, "Library", "Application Support", "Claude"), "Claude-Desktop-data"},
		claudeMove{filepath.Join(home, ".claude"), "legacy-claude"},
	)
	return plan, nil
}

func maintenanceCommand(bin string, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd
}

func restoreClaudeSessions(dest string) error {
	lock, err := lockClaudeMaintenance()
	if err != nil {
		return err
	}
	defer lock.Close()
	backup, err := vault.LatestClaudeSessionBackup(vault.Dir())
	if err != nil {
		return fmt.Errorf("check Claude session backups: %w", err)
	}
	if backup == "" {
		return errors.New("no Claude session backup yet; Ithildin saves one during a Claude reinstall")
	}
	if err := requireClaudeClosed(); err != nil {
		return err
	}
	count, err := copyClaudeSessions(backup, dest)
	if err != nil {
		return err
	}
	fmt.Printf("Restored %d session files to %s. Run /resume from the original project directory.\n", count, dest)
	return nil
}

// copyClaudeSessions never rewrites an existing transcript. Only native session
// files are restored; OAuth, settings, and caches remain in the recovery folder.
func copyClaudeSessions(src, dst string) (int, error) {
	if _, err := os.Stat(src); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return 0, err
	}
	if info, err := os.Lstat(dst); err != nil || !info.IsDir() {
		return 0, errors.New("session destination must be a directory")
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	count := 0
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.Type().IsRegular() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if err := root.MkdirAll(filepath.Dir(rel), 0o700); err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		dest, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			old, oldErr := root.ReadFile(rel)
			original, sourceErr := os.ReadFile(path)
			if oldErr == nil && sourceErr == nil && bytes.Equal(old, original) {
				return nil
			}
			return fmt.Errorf("existing session differs: %s", out)
		}
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(dest, in)
		if err := errors.Join(copyErr, dest.Close()); err != nil {
			root.Remove(rel)
			return err
		}
		count++
		return nil
	})
	return count, err
}
