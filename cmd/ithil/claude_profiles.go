package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

const tunlockCLI = tunlock.InstalledCLI
const tunlockApp = "/Applications/Tunlock.app/Contents/MacOS/Tunlock"
const installedTunlockConfig = tunlock.InstalledConfig

func cmdClaude(args []string) error {
	const usage = "usage: ithil claude add NAME EMAIL [CONFIG] | list | use NAME [--reinstall] [-- ARGS...] | launch [ARGS...] | setup-shell | adopt NAME | reinstall | restore [NAME] | copy-config FROM TO [--only PARTS | --all]"
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "setup-shell" {
		if len(args) != 1 {
			return errors.New(usage)
		}
		return installClaudeShell()
	}
	c, err := newClient()
	if err != nil {
		return err
	}
	switch args[0] {
	case "add":
		// Without CONFIG the profile is direct: Claude runs without Tunlock.
		if len(args) != 3 && len(args) != 4 {
			return errors.New(usage)
		}
		profile := vault.ClaudeProfile{Name: args[1], Email: args[2]}
		if len(args) == 4 {
			path, err := filepath.Abs(args[3])
			if err != nil {
				return err
			}
			profile.TunlockConfig = path
		}
		return c.do(http.MethodPut, "/api/claude-profiles", profile, nil)
	case "list":
		if len(args) != 1 {
			return errors.New(usage)
		}
		var profiles []struct {
			vault.ClaudeProfile
			Direct bool `json:"direct"`
		}
		if err := c.do(http.MethodGet, "/api/claude-profiles", nil, &profiles); err != nil {
			return err
		}
		for _, p := range profiles {
			source := p.TunlockConfig
			if p.Direct {
				source = "(no Tunlock)"
			}
			if source == "" {
				source = "(saved Tunlock configuration)"
			}
			fmt.Printf("%s\t%s\t%s\n", p.Name, p.Email, source)
		}
		return nil
	case "copy-config":
		// FROM is another account or "legacy" (Claude Code before accounts).
		// Without flags everything but chats is copied.
		var items []string
		switch {
		case len(args) == 3:
		case len(args) == 4 && args[3] == "--all":
			items = vault.ClaudeItems
		case len(args) == 5 && args[3] == "--only":
			items = strings.Split(args[4], ",")
		default:
			return fmt.Errorf("%s\nparts: %s", usage, strings.Join(vault.ClaudeItems, ","))
		}
		var report vault.ClaudeCopyReport
		body := map[string]any{"from": args[1], "items": items}
		if err := c.do(http.MethodPost, "/api/claude-profiles/"+url.PathEscape(args[2])+"/copy-config", body, &report); err != nil {
			return err
		}
		fmt.Printf("Copied %d, already there %d.\n", report.Copied, report.Unchanged)
		for _, kept := range report.Kept {
			fmt.Printf("kept %s (the account has its own version)\n", kept)
		}
		return nil
	case "launch":
		return runActiveClaude(c, "", args[1:], false)
	case "adopt":
		if len(args) != 2 {
			return errors.New(usage)
		}
		return runActiveClaude(c, args[1], nil, true)
	case "reinstall":
		if len(args) != 1 {
			return errors.New(usage)
		}
		return reinstallClaude(c)
	case "restore":
		if len(args) > 2 {
			return errors.New(usage)
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		dir := filepath.Join(home, ".claude")
		if len(args) == 2 {
			var profile vault.ClaudeProfile
			if err := c.do(http.MethodGet, "/api/claude-profiles/"+url.PathEscape(args[1]), nil, &profile); err != nil {
				return err
			}
			dir = vault.ClaudeProfileDir(vault.Dir(), profile.Name)
		}
		return restoreClaudeSessions(filepath.Join(dir, "projects"))
	case "use":
		if len(args) < 2 {
			return errors.New(usage)
		}
		launchArgs := args[2:]
		reinstall := len(launchArgs) > 0 && launchArgs[0] == "--reinstall"
		if reinstall {
			launchArgs = launchArgs[1:]
		}
		if len(launchArgs) > 0 {
			if launchArgs[0] != "--" {
				return errors.New(usage)
			}
			launchArgs = launchArgs[1:]
		}
		var profile vault.ClaudeProfile
		if err := c.do(http.MethodGet, "/api/claude-profiles/"+url.PathEscape(args[1]), nil, &profile); err != nil {
			return err
		}
		return useClaudeProfile(c, profile, launchArgs, reinstall)
	}
	return errors.New(usage)
}

func useClaudeProfile(c *client, profile vault.ClaudeProfile, args []string, reinstall bool) error {
	dir := vault.ClaudeProfileDir(vault.Dir(), profile.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	lock, err := lockClaudeMaintenance()
	if err != nil {
		return err
	}
	defer lock.Close()

	if err := requireClaudeClosed(); err != nil {
		return err
	}
	if err := syncClaudeArchive(c); err != nil {
		return err
	}
	selected, err := switchTunlockFor(profile)
	if err != nil {
		return err
	}
	if err := requireClaudeClosed(); err != nil {
		return err
	}
	if reinstall {
		if err := reinstallClaudeUnderTunlock(c, selected); err != nil {
			return err
		}
	}
	return finishClaudeSwitch(c, lock, profile, dir, selected, args)
}

// switchTunlockFor makes Tunlock use the profile's configuration, asking the
// user to confirm it in Tunlock when it differs. Nil for a direct profile.
func switchTunlockFor(profile vault.ClaudeProfile) (*tunlock.EffectiveConfig, error) {
	if profile.Direct() {
		return nil, nil
	}
	candidate, err := stageClaudeTunlockConfig(profile)
	if err != nil {
		return nil, err
	}
	defer os.Remove(candidate)
	selected, err := configValues(tunlockCLI, candidate)
	if err != nil {
		return nil, err
	}
	current, err := configValues(tunlockCLI, installedTunlockConfig)
	if err != nil {
		return nil, err
	}
	if selected.Anchor() == "" || selected.Anchor() != current.Anchor() {
		return nil, errors.New("profile cannot change the active Tunlock firewall anchor")
	}
	if selected != current {
		original, err := exec.Command(tunlockCLI, "status", "--porcelain").Output()
		if err != nil || !strings.Contains("\n"+string(original)+"\n", "\nverdict=protected\n") {
			return nil, errors.New("turn on the current Tunlock profile before switching to a different configuration")
		}
		if err := reviewTunlockProfile(candidate); err != nil {
			return nil, err
		}
		fmt.Fprintln(os.Stderr, "Review the profile in Tunlock and choose Apply and Turn On.")
		if err := waitTunlockConfig(selected); err != nil {
			return nil, err
		}
	}
	return &selected, nil
}

func finishClaudeSwitch(c *client, lock *os.File, profile vault.ClaudeProfile, dir string, selected *tunlock.EffectiveConfig, args []string) error {
	if err := cleanClaudeCache(dir); err != nil {
		return err
	}
	claude, err := exec.LookPath("claude")
	if errors.Is(err, exec.ErrNotFound) {
		brew, brewErr := exec.LookPath("brew")
		if brewErr != nil {
			return errors.New("Claude Code and Homebrew are both missing")
		}
		// Homebrew invokes downloaded installers. Run it only through a verified exit.
		if err := runUnderTunlock(selected, brew, "install", "--cask", "claude-code"); err != nil {
			return err
		}
		claude, err = exec.LookPath("claude")
	}
	if err != nil {
		return err
	}
	if _, err := claudeProfileLogin(dir, claude, profile.Email); err != nil {
		return err
	}
	if err := runUnderTunlock(selected, "/usr/bin/true"); err != nil {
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
	if err := configureClaudeProfileIntegration(c, profile.Name); err != nil {
		return err
	}
	if err := shareClaudeProfileLock(lock, profile.Name); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Claude profile %s (%s). Use /login if sign-in is required.\n", profile.Name, profile.Email)
	if err := runUnderTunlock(selected, "/usr/bin/env", claudeEnvironment(dir, claude, args)...); err != nil {
		return err
	}
	_, err = claudeProfileLogin(dir, claude, profile.Email)
	return err
}

func claudeEnvironment(dir, bin string, args []string) []string {
	// A provider or credential from the parent shell would override the CLI login.
	env := []string{
		"-u", "ANTHROPIC_API_KEY", "-u", "ANTHROPIC_AUTH_TOKEN",
		"-u", "CLAUDE_CODE_OAUTH_TOKEN", "-u", "CLAUDE_CODE_OAUTH_TOKEN_FILE",
		"-u", "CLAUDE_CODE_USE_BEDROCK", "-u", "CLAUDE_CODE_USE_VERTEX",
		"-u", "CLAUDE_CODE_USE_FOUNDRY",
		"BROWSER=/usr/bin/false", "CLAUDE_CONFIG_DIR=" + dir, bin,
	}
	return append(env, args...)
}

func cleanClaudeCache(dir string) error {
	// Move cache aside in the same profile. A failed launch never destroys it.
	cache := filepath.Join(dir, "cache")
	info, err := os.Lstat(cache)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("Claude cache is not a directory")
	}
	quarantine := filepath.Join(filepath.Dir(dir), "cache-previous")
	if err := os.RemoveAll(quarantine); err != nil {
		return err
	}
	return os.Rename(cache, quarantine)
}

func requireClaudeClosed() error {
	out, err := exec.Command(tunlockCLI, "ai-clients").Output()
	if err != nil {
		return fmt.Errorf("could not check running Claude clients: %w", err)
	}
	for _, name := range strings.Fields(string(out)) {
		if strings.EqualFold(name, "claude") || strings.EqualFold(name, "claude.exe") {
			return errors.New("Claude is running; close Claude Code and retry the switch")
		}
	}
	// Some npm builds use the name claude.exe, which older Tunlock releases omit.
	for _, name := range []string{"claude", "claude.exe"} {
		err := exec.Command("/usr/bin/pgrep", "-x", name).Run()
		if err == nil {
			return errors.New("Claude Code is still running; close it and retry")
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return errors.New("could not verify that Claude Code is closed")
		}
	}
	return nil
}

func configValues(bin, path string) (tunlock.EffectiveConfig, error) {
	return tunlock.ConfigValues(context.Background(), bin, path)
}

func waitTunlockConfig(want tunlock.EffectiveConfig) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		current, _ := configValues(tunlockCLI, installedTunlockConfig)
		out, _ := exec.CommandContext(ctx, tunlockCLI, "status", "--porcelain").Output()
		if current == want && strings.Contains("\n"+string(out)+"\n", "\nverdict=protected\n") {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the selected Tunlock configuration was not confirmed; Claude was not launched")
		case <-ticker.C:
		}
	}
}

func reviewTunlockProfile(path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, tunlockApp, "--review-profile", path).Run(); err != nil {
		return fmt.Errorf("prepare Tunlock profile for review: %w", err)
	}
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-a", "/Applications/Tunlock.app").Run(); err != nil {
		return fmt.Errorf("open Tunlock to review the saved profile: %w", err)
	}
	return nil
}

// runUnderTunlock runs bin through tunlock run after checking that the active
// Tunlock configuration is want. A nil want is a direct profile: no Tunlock.
func runUnderTunlock(want *tunlock.EffectiveConfig, bin string, args ...string) error {
	if want == nil {
		cmd := exec.Command(bin, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return cmd.Run()
	}
	// Give tunlock run the exact bytes that we matched. Its fresh check binds
	// the approved launch to the guard's hash of the active configuration.
	config, err := tunlock.ReadConfig(installedTunlockConfig)
	if err != nil {
		return err
	}
	tmp, err := tunlock.StageConfig(config)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	got, err := configValues(tunlockCLI, tmp)
	if err != nil {
		return err
	}
	if got != *want {
		return errors.New("Tunlock configuration changed before launch")
	}
	cmd := exec.Command(tunlockCLI, append([]string{"run", "--", bin}, args...)...)
	cmd.Env = append(os.Environ(), "TUNLOCK_CONF="+tmp)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
