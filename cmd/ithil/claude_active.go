package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/chats"
	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

func activeClaudeProfilePath() string {
	return filepath.Join(vault.Dir(), "claude-active-profile")
}

func readActiveClaudeProfile() (string, error) {
	data, err := os.ReadFile(activeClaudeProfilePath())
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("no active Claude account; select and sign in to one in Ithildin")
	}
	return strings.TrimSpace(string(data)), err
}

func writeActiveClaudeProfile(name string) error {
	f, err := os.CreateTemp(vault.Dir(), ".claude-active-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := fmt.Fprintln(f, name)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), activeClaudeProfilePath())
}

func syncClaudeArchive(c *client) error {
	var report chats.Report
	if err := c.do(http.MethodPost, "/api/chats/sync", nil, &report); err != nil {
		return fmt.Errorf("sync chat archive: %w", err)
	}
	for _, warning := range report.Errors {
		if strings.HasPrefix(warning, "claude") {
			return fmt.Errorf("Claude chat archive: %s", warning)
		}
	}
	return nil
}

func stageClaudeTunlockConfig(profile vault.ClaudeProfile) (string, error) {
	config := profile.TunlockConfigText
	if profile.TunlockConfig != "" {
		var err error
		config, err = tunlock.ReadConfig(profile.TunlockConfig)
		if err != nil {
			return "", err
		}
	}
	return tunlock.StageConfig(config)
}

// activeTunlockFor checks that Tunlock runs the profile's configuration.
// Nil for a direct profile, which does not use Tunlock.
func activeTunlockFor(profile vault.ClaudeProfile) (*tunlock.EffectiveConfig, error) {
	if profile.Direct() {
		return nil, nil
	}
	candidate, err := stageClaudeTunlockConfig(profile)
	if err != nil {
		return nil, err
	}
	defer os.Remove(candidate)
	effective, err := configValues(tunlockCLI, candidate)
	if err != nil {
		return nil, err
	}
	current, err := configValues(tunlockCLI, installedTunlockConfig)
	if err != nil {
		return nil, err
	}
	if effective != current {
		return nil, errors.New("Tunlock does not match the selected Claude account; switch accounts in Ithildin")
	}
	return &effective, nil
}

func runActiveClaude(c *client, name string, args []string, adopt bool) error {
	authChange := len(args) >= 2 && args[0] == "auth" && (args[1] == "login" || args[1] == "logout")
	acquire := lockClaudeSession
	if adopt || authChange {
		acquire = lockClaudeMaintenance
	}
	lock, err := acquire()
	if err != nil {
		return err
	}
	defer lock.Close()
	if !adopt {
		name, err = readActiveClaudeProfile()
		if err != nil {
			return err
		}
	}
	var profile vault.ClaudeProfile
	if err := c.do(http.MethodGet, "/api/claude-profiles/"+url.PathEscape(name), nil, &profile); err != nil {
		return err
	}
	effective, err := activeTunlockFor(profile)
	if err != nil {
		return err
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		return err
	}
	dir := vault.ClaudeProfileDir(vault.Dir(), profile.Name)
	logout := !adopt && len(args) == 2 && args[0] == "auth" && args[1] == "logout"
	loggedIn, err := claudeProfileLogin(dir, bin, profile.Email)
	if err != nil && !logout {
		return err
	}
	if !adopt {
		if !logout {
			if err := configureClaudeProfileIntegration(c, profile.Name); err != nil {
				return err
			}
			syncClaudeStatusLine(c, profile.Name)
			home, _ := os.UserHomeDir()
			from, err := bringClaudeSession(dir, resumeSessionID(args), claudeSessionSources(vault.ClaudeProfilesDir(vault.Dir()), home))
			if err != nil {
				return err
			}
			if from != "" {
				fmt.Fprintf(os.Stderr, "Copied this chat from %s into the active account.\n", from)
			}
		}
		return runUnderTunlock(effective, "/usr/bin/env", claudeEnvironment(dir, bin, args)...)
	}
	if !loggedIn {
		return errors.New("sign in to the selected Claude account before making it active")
	}
	if err := requireClaudeClosed(); err != nil {
		return err
	}
	if err := runUnderTunlock(effective, "/usr/bin/true"); err != nil {
		return err
	}
	if err := syncClaudeArchive(c); err != nil {
		return err
	}
	if err := retireGlobalClaudeData(); err != nil {
		return err
	}
	if err := installClaudeShell(); err != nil {
		return err
	}
	if err := writeActiveClaudeProfile(profile.Name); err != nil {
		return err
	}
	syncClaudeStatusLine(c, profile.Name)
	return nil
}

func claudeProfileLogin(dir, bin, email string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw, runErr := exec.CommandContext(ctx, "/usr/bin/env", claudeEnvironment(dir, bin, []string{"auth", "status", "--json"})...).Output()
	var status struct {
		LoggedIn bool
		Email    string
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return false, errors.New("could not verify Claude Code authentication status")
	}
	if !status.LoggedIn {
		return false, nil
	}
	if runErr != nil || !strings.EqualFold(strings.TrimSpace(status.Email), email) {
		return false, errors.New("Claude login does not match the account selected in Ithildin")
	}
	return true, nil
}

func retireGlobalClaudeData() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// ~/.claude.json is not moved to recovery: it keeps only its MCP
	// servers, so their connections stay as they were. Login state and the
	// rest go; rules and memory live in ~/.claude, which is moved below.
	global := agents.Env{Home: home}
	servers, err := global.GlobalClaudeMCPServers()
	if err != nil {
		return err
	}
	if err := errors.Join(global.TrimGlobalClaude(), global.RestoreGlobalClaudeMCP(servers)); err != nil {
		return fmt.Errorf("trim global Claude config: %w", err)
	}
	paths := []claudeMove{
		{filepath.Join(home, ".claude"), "legacy-claude"},
		{filepath.Join(home, "Library", "Caches", "Claude"), "desktop-cache"},
		{filepath.Join(home, "Library", "Application Support", "Claude"), "desktop-data"},
	}
	var recovery string
	for _, entry := range paths {
		if _, err := os.Lstat(entry.path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if recovery == "" {
			root := filepath.Join(vault.Dir(), "claude-recovery")
			if err := os.MkdirAll(root, 0o700); err != nil {
				return err
			}
			recovery, err = os.MkdirTemp(root, "global-")
			if err != nil {
				return err
			}
		}
		if err := os.Rename(entry.path, filepath.Join(recovery, entry.name)); err != nil {
			return fmt.Errorf("move old Claude data into Ithildin: %w", err)
		}
	}
	return retireGlobalClaudeLogin()
}

// Claude Code keeps the default credential in a separate macOS Keychain item.
// Profile-specific services have different names and remain owned by Claude.
func retireGlobalClaudeLogin() error {
	const service = "Claude Code-credentials"
	err := exec.Command("/usr/bin/security", "find-generic-password", "-s", service).Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check the default Claude Code Keychain entry: %w", err)
	}
	if err := exec.Command("/usr/bin/security", "delete-generic-password", "-s", service).Run(); err != nil {
		return fmt.Errorf("remove the default Claude Code Keychain entry: %w", err)
	}
	return nil
}

func configureClaudeProfileIntegration(c *client, name string) error {
	if err := c.do(http.MethodPost, "/api/claude-profiles/"+url.PathEscape(name)+"/integration", nil, nil); err != nil {
		return fmt.Errorf("configure Ithildin integration for Claude profile: %w", err)
	}
	return nil
}

// syncClaudeStatusLine applies the status line choice to the account. A
// failure is only reported: Claude works without its status line.
func syncClaudeStatusLine(c *client, name string) {
	if err := c.do(http.MethodPost, "/api/claude-profiles/"+url.PathEscape(name)+"/statusline", nil, nil); err != nil {
		fmt.Fprintf(os.Stderr, "ithil: status line not updated: %v\n", err)
	}
}
