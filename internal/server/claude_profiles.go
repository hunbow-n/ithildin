package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/agents"
	"github.com/hunbow-n/ithildin/internal/tunlock"
	"github.com/hunbow-n/ithildin/internal/vault"
)

var claudeProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func (d *Daemon) registerClaudeProfiles(handle func(string, func(http.ResponseWriter, *http.Request))) {
	handle("GET /api/claude-profiles", func(w http.ResponseWriter, _ *http.Request) {
		// The saved Tunlock text stays on the daemon; "direct" tells whether there is any.
		type listed struct {
			vault.ClaudeProfile
			Direct bool `json:"direct"`
			Active bool `json:"active"`
		}
		active, hasActive := d.activeClaudeProfile()
		profiles := []listed{}
		for _, p := range d.Store.Snapshot().ClaudeProfiles {
			direct := p.Direct()
			p.TunlockConfigText = ""
			profiles = append(profiles, listed{ClaudeProfile: p, Direct: direct, Active: hasActive && p.Name == active})
		}
		sort.Slice(profiles, func(i, j int) bool { return profiles[i].Name < profiles[j].Name })
		writeJSON(w, http.StatusOK, profiles)
	})
	handle("GET /api/claude-profiles/network/status", func(w http.ResponseWriter, r *http.Request) {
		active := []string{}
		status := "unknown"
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		out, _ := exec.CommandContext(ctx, tunlock.InstalledCLI, "status", "--porcelain").Output()
		for _, line := range strings.Split(string(out), "\n") {
			if value, ok := strings.CutPrefix(line, "verdict="); ok {
				status = value
				break
			}
		}
		current, err := tunlock.ConfigValues(r.Context(), tunlock.InstalledCLI, tunlock.InstalledConfig)
		if err == nil {
			for name, p := range d.Store.Snapshot().ClaudeProfiles {
				if p.Direct() {
					continue
				}
				if cfg, err := configuredTunlock(r.Context(), p); err == nil && cfg.SameProfile(current) {
					active = append(active, name)
				}
			}
			sort.Strings(active)
		}
		writeJSON(w, http.StatusOK, map[string]any{"configured_profiles": active, "verdict": status})
	})
	handle("GET /api/claude-profiles/recovery/status", func(w http.ResponseWriter, _ *http.Request) {
		backup, err := vault.LatestClaudeSessionBackup(d.Dir)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"available": backup != ""})
	})
	handle("GET /api/claude-profiles/config/current", func(w http.ResponseWriter, _ *http.Request) {
		config, err := tunlock.ReadConfig(tunlock.InstalledConfig)
		if err != nil {
			fail(w, http.StatusNotFound, fmt.Errorf("read current Tunlock config: %w", err))
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"text": config})
	})
	// Rules and memory each account keeps for itself; copying is the user's choice.
	handle("GET /api/claude-profiles/config/sources", func(w http.ResponseWriter, _ *http.Request) {
		type source struct {
			ID      string               `json:"id"`
			Title   string               `json:"title"`
			Profile bool                 `json:"profile"`
			Saved   time.Time            `json:"saved,omitzero"`
			Summary vault.ClaudePortable `json:"summary"`
		}
		out := []source{}
		for name, p := range d.Store.Snapshot().ClaudeProfiles {
			sum, err := vault.ClaudePortableSummary(vault.ClaudeProfileDir(d.Dir, name))
			if err != nil {
				fail(w, http.StatusInternalServerError, err)
				return
			}
			title := p.DisplayName
			if title == "" {
				title = name
			}
			out = append(out, source{ID: name, Title: title, Profile: true, Summary: sum})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Title < out[j].Title })
		for _, l := range vault.LegacyClaudeConfigs(d.Dir) {
			if l.Redundant {
				continue
			}
			out = append(out, source{ID: l.ID, Title: "Claude Code before accounts", Saved: l.Saved, Summary: l.Summary})
		}
		writeJSON(w, http.StatusOK, out)
	})
	handle("POST /api/claude-profiles/{name}/copy-config", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			From string `json:"from"`
			// Parts to copy; none means everything but chats.
			Items []string `json:"items"`
		}
		if err := readJSON(r, &input); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		items, err := vault.ParseClaudeItems(input.Items)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		name, profiles := r.PathValue("name"), d.Store.Snapshot().ClaudeProfiles
		if _, ok := profiles[name]; !ok || !claudeProfileName.MatchString(name) {
			fail(w, http.StatusNotFound, fmt.Errorf("Claude profile not found"))
			return
		}
		var src string
		switch _, ok := profiles[input.From]; {
		case strings.HasPrefix(input.From, "legacy"):
			src = vault.LegacyClaudeConfig(d.Dir, input.From)
		case ok && input.From != name && claudeProfileName.MatchString(input.From):
			src = vault.ClaudeProfileDir(d.Dir, input.From)
		}
		if src == "" {
			fail(w, http.StatusBadRequest, fmt.Errorf("choose another account or the old Claude Code installation to copy from"))
			return
		}
		report, err := vault.CopyClaudePortable(src, vault.ClaudeProfileDir(d.Dir, name), items)
		if err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, report)
	})
	handle("POST /api/claude-profiles/{name}/integration", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if _, ok := d.Store.Snapshot().ClaudeProfiles[name]; !ok || !claudeProfileName.MatchString(name) {
			fail(w, http.StatusNotFound, fmt.Errorf("Claude profile not found"))
			return
		}
		if err := d.configureClaudeProfileIntegration(name); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET /api/claude-statusline", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"enabled": d.Store.Snapshot().Settings.ClaudeStatusLineOn()})
	})
	// The user's switch: applies to every account at once.
	handle("PUT /api/claude-statusline", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Enabled bool `json:"enabled"`
		}
		if err := readJSON(r, &input); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if err := d.Store.Update(func(s *vault.State) error {
			s.Settings.ClaudeStatusLine = &input.Enabled
			return nil
		}); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		var errs []error
		for name := range d.Store.Snapshot().ClaudeProfiles {
			errs = append(errs, d.syncClaudeStatusLine(name))
		}
		if err := errors.Join(errs...); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"enabled": input.Enabled})
	})
	// Called on every account switch and Claude start.
	handle("POST /api/claude-profiles/{name}/statusline", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if _, ok := d.Store.Snapshot().ClaudeProfiles[name]; !ok || !claudeProfileName.MatchString(name) {
			fail(w, http.StatusNotFound, fmt.Errorf("Claude profile not found"))
			return
		}
		// A new account gets the shared instructions before its first session.
		d.repairInstructions()
		if err := d.syncClaudeStatusLine(name); err != nil {
			fail(w, http.StatusInternalServerError, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET /api/claude-profiles/{name}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := d.Store.Snapshot().ClaudeProfiles[r.PathValue("name")]
		if !ok {
			fail(w, http.StatusNotFound, fmt.Errorf("Claude profile not found"))
			return
		}
		writeJSON(w, http.StatusOK, p)
	})
	handle("PATCH /api/claude-profiles/{name}", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			DisplayName string `json:"display_name"`
		}
		if err := readJSON(r, &input); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		name, title := r.PathValue("name"), strings.TrimSpace(input.DisplayName)
		if err := validateClaudeTitle(title); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		var updated vault.ClaudeProfile
		if err := d.Store.Update(func(s *vault.State) error {
			p, ok := s.ClaudeProfiles[name]
			if !ok {
				return fmt.Errorf("Claude profile not found")
			}
			p.DisplayName = title
			s.ClaudeProfiles[name] = p
			updated = p
			return nil
		}); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		updated.TunlockConfigText = ""
		writeJSON(w, http.StatusOK, updated)
	})
	handle("PUT /api/claude-profiles", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			vault.ClaudeProfile
			UseCurrent bool `json:"use_current"`
		}
		if err := readJSON(r, &input); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		p := input.ClaudeProfile
		p.Name, p.Email = strings.TrimSpace(p.Name), strings.TrimSpace(p.Email)
		p.DisplayName = strings.TrimSpace(p.DisplayName)
		if p.Name == "" || p.DisplayName != "" {
			if err := validateClaudeTitle(p.DisplayName); err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
		}
		if p.Name == "" {
			p.Name = "claude-" + strings.ToLower(rand.Text())
		}
		if !claudeProfileName.MatchString(p.Name) {
			fail(w, http.StatusBadRequest, fmt.Errorf("profile name must use lowercase letters, digits, hyphens or underscores"))
			return
		}
		addr, err := mail.ParseAddress(p.Email)
		if err != nil || addr.Address != p.Email {
			fail(w, http.StatusBadRequest, fmt.Errorf("enter the email address used to sign in to Claude"))
			return
		}
		path := p.TunlockConfig
		switch {
		case input.UseCurrent && (path != "" || p.TunlockConfigText != ""), path != "" && p.TunlockConfigText != "":
			fail(w, http.StatusBadRequest, fmt.Errorf("choose one Tunlock configuration source"))
			return
		case input.UseCurrent:
			p.TunlockConfigText, err = tunlock.ReadConfig(tunlock.InstalledConfig)
		case path != "":
			if !filepath.IsAbs(path) {
				fail(w, http.StatusBadRequest, fmt.Errorf("Tunlock configuration must be an absolute path"))
				return
			}
			path = filepath.Clean(path)
			p.TunlockConfig = path
		}
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		// No configuration at all: a direct profile, for a Mac without Tunlock.
		direct := path == "" && p.TunlockConfigText == ""
		if path == "" && !direct {
			path, err = tunlock.StageConfig(p.TunlockConfigText)
			if err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
			defer os.Remove(path)
		}
		if !direct {
			if _, err := tunlock.ConfigValues(r.Context(), tunlock.InstalledCLI, path); err != nil {
				fail(w, http.StatusBadRequest, err)
				return
			}
		}
		err = d.Store.Update(func(s *vault.State) error {
			if prev, ok := s.ClaudeProfiles[p.Name]; ok {
				if !strings.EqualFold(prev.Email, p.Email) {
					return fmt.Errorf("this profile already has an account; create a different profile for a different email address")
				}
				if p.DisplayName == "" {
					p.DisplayName = prev.DisplayName
				}
			}
			if s.ClaudeProfiles == nil {
				s.ClaudeProfiles = make(map[string]vault.ClaudeProfile)
			}
			s.ClaudeProfiles[p.Name] = p
			return nil
		})
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		p.TunlockConfigText = ""
		writeJSON(w, http.StatusOK, p)
	})
}

func validateClaudeTitle(title string) error {
	if title == "" || utf8.RuneCountInString(title) > 100 || strings.ContainsFunc(title, unicode.IsControl) {
		return fmt.Errorf("enter a name between 1 and 100 characters")
	}
	return nil
}

func configuredTunlock(ctx context.Context, p vault.ClaudeProfile) (tunlock.EffectiveConfig, error) {
	if p.TunlockConfig != "" {
		return tunlock.ConfigValues(ctx, tunlock.InstalledCLI, p.TunlockConfig)
	}
	path, err := tunlock.StageConfig(p.TunlockConfigText)
	if err != nil {
		return "", err
	}
	defer os.Remove(path)
	return tunlock.ConfigValues(ctx, tunlock.InstalledCLI, path)
}

// syncClaudeStatusLine makes the account's settings.json match the user's
// choice. Only Ithildin's own entries are added or removed.
func (d *Daemon) syncClaudeStatusLine(name string) error {
	scripts := vault.ClaudeStatusLineDir(d.Dir)
	on := d.Store.Snapshot().Settings.ClaudeStatusLineOn()
	if on {
		if err := agents.InstallClaudeStatusLineScripts(scripts, agents.SystemLanguageRussian()); err != nil {
			return fmt.Errorf("install status line: %w", err)
		}
	}
	settings := filepath.Join(vault.ClaudeProfileDir(d.Dir, name), "settings.json")
	if err := agents.SetClaudeStatusLine(settings, scripts, on); err != nil {
		return fmt.Errorf("status line for %s: %w", name, err)
	}
	return nil
}
