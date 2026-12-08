package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/internal/config"
)

func TestConfigureAGYTitleMigration(t *testing.T) {
	originalConfigDir := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = originalConfigDir })
	group := agyInstallGroup()
	const foreignGroup = "tg-cli-fedcba9876543210"
	const customTitle = "printf 'custom title\\n'"
	const binary = "/new path/tg-cli's"
	legacy := func(group, original string) string {
		return fmt.Sprintf("'/old path/tg-cli' agy-title -- %s \"%x\"", group, original)
	}
	wrapped := func(group, original string) string {
		return fmt.Sprintf("'/new path/tg-cli'\\''s' statusline --backend agy -- %s \"%x\"", group, original)
	}

	for _, test := range []struct {
		name        string
		before      string
		upgraded    string
		installed   string
		uninstalled string
	}{
		{name: "unowned custom title", before: customTitle, upgraded: customTitle, installed: wrapped(group, customTitle), uninstalled: customTitle},
		{name: "owned legacy wrapper", before: legacy(group, customTitle), upgraded: wrapped(group, customTitle), installed: wrapped(group, customTitle), uninstalled: customTitle},
		{name: "owned legacy wrapper without original", before: legacy(group, ""), upgraded: wrapped(group, ""), installed: wrapped(group, "")},
		{name: "owned new wrapper", before: wrapped(group, customTitle), upgraded: wrapped(group, customTitle), installed: wrapped(group, customTitle), uninstalled: customTitle},
		{name: "foreign legacy wrapper", before: legacy(foreignGroup, customTitle), upgraded: legacy(foreignGroup, customTitle), installed: legacy(foreignGroup, customTitle), uninstalled: legacy(foreignGroup, customTitle)},
		{name: "foreign new wrapper", before: wrapped(foreignGroup, customTitle), upgraded: wrapped(foreignGroup, customTitle), installed: wrapped(foreignGroup, customTitle), uninstalled: wrapped(foreignGroup, customTitle)},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, operation := range []string{"install", "upgrade"} {
				t.Run(operation, func(t *testing.T) {
					home := t.TempDir()
					dir := helpers.AGYConfigDir(home)
					settingsPath := filepath.Join(dir, "settings.json")
					initial := map[string]any{
						"title":          map[string]any{"command": test.before, "type": "keep"},
						"toolPermission": "always-proceed",
					}
					if err := os.MkdirAll(filepath.Join(dir, "cache"), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(settingsPath, agyJSON(initial), 0600); err != nil {
						t.Fatal(err)
					}
					hooksPath := filepath.Join(dir, "hooks.json")
					onboardingPath := filepath.Join(dir, "cache", "onboarding.json")
					const foreignHooks = `{"foreign":{"enabled":false}}`
					const onboarding = `{"onboardingComplete":true,"unrelated":1}`
					for path, contents := range map[string]string{hooksPath: foreignHooks, onboardingPath: onboarding} {
						if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
							t.Fatal(err)
						}
					}
					read := func(path string) []byte {
						t.Helper()
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						return data
					}
					assertTitle := func(want string) {
						t.Helper()
						settings, err := readAGYConfig(settingsPath)
						if err != nil {
							t.Fatal(err)
						}
						title, command, err := readAGYTitle(settingsPath, settings)
						if err != nil || command != want {
							t.Fatalf("title command = %q, error = %v, want %q", command, err, want)
						}
						if want == "" && len(title["command"]) != 0 {
							t.Fatalf("empty original should remove the title command: %s", title["command"])
						}
						if string(title["type"]) != `"keep"` || string(settings["toolPermission"]) != `"always-proceed"` {
							t.Fatalf("unrelated settings changed: %s", read(settingsPath))
						}
					}
					if operation == "upgrade" {
						before := read(settingsPath)
						if err := migrateAGYSettings(home, binary); err != nil {
							t.Fatal(err)
						}
						assertTitle(test.upgraded)
						after := read(settingsPath)
						if test.upgraded == test.before && !bytes.Equal(before, after) {
							t.Fatal("migration rewrote settings without an owned legacy wrapper")
						}
						if err := migrateAGYSettings(home, "/ignored binary"); err != nil {
							t.Fatal(err)
						}
						if !bytes.Equal(after, read(settingsPath)) || string(read(hooksPath)) != foreignHooks || string(read(onboardingPath)) != onboarding {
							t.Fatal("migration changed settings on repeat or touched hooks or onboarding")
						}
					}
					if err := configureAGY(home, binary, 12500, false, false); err != nil {
						t.Fatal(err)
					}
					assertTitle(test.installed)
					after := read(settingsPath)
					if err := configureAGY(home, "/ignored binary", 12500, false, false); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(after, read(settingsPath)) {
						t.Fatal("reinstall rewrote existing title wrapper")
					}
					if err := configureAGY(home, binary, 12500, true, false); err != nil {
						t.Fatal(err)
					}
					assertTitle(test.uninstalled)
					hooks, err := readAGYConfig(hooksPath)
					if err != nil || string(hooks["foreign"]) == "" || len(hooks) != 1 {
						t.Fatalf("uninstall changed foreign hooks: %s, error: %v", read(hooksPath), err)
					}
				})
			}
		})
	}
}

func TestMigrateAGYSettingsMissingSettings(t *testing.T) {
	home := t.TempDir()
	if err := migrateAGYSettings(home, "/unused"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(helpers.AGYConfigDir(home)); !os.IsNotExist(err) {
		t.Fatalf("migration unexpectedly created AGY configuration: %v", err)
	}
}

func TestConfigureAGYFooterOwnership(t *testing.T) {
	originalConfigDir := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = originalConfigDir })
	home := t.TempDir()
	settingsPath := filepath.Join(helpers.AGYConfigDir(home), "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0700); err != nil {
		t.Fatal(err)
	}
	configure := func(binary string, uninstall bool) {
		t.Helper()
		if err := configureAGY(home, binary, 12500, uninstall, !uninstall); err != nil {
			t.Fatal(err)
		}
	}
	footer := func() json.RawMessage {
		t.Helper()
		settings, err := readAGYConfig(settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		return settings["statusLine"]
	}
	checkManaged := func(binary string) {
		t.Helper()
		var value struct{ Command string }
		want := agyShellArg(binary) + " statusline --backend agy-footer -- " + agyInstallGroup()
		if err := json.Unmarshal(footer(), &value); err != nil || value.Command != want {
			t.Fatalf("footer command = %q, want %q: %v", value.Command, want, err)
		}
	}
	const original, updated = "/first binary/tg-cli", "/new path/tg-cli's"
	configure(original, false)
	checkManaged(original)
	if err := migrateAGYSettings(home, updated); err != nil {
		t.Fatal(err)
	}
	checkManaged(updated)
	configure(updated, true)
	if raw := footer(); raw != nil {
		t.Fatalf("uninstall left the managed footer: %s", raw)
	}

	foreign := json.RawMessage(`{"type":"command","command":"'/other' statusline --backend agy-footer -- tg-cli-fedcba9876543210","enabled":false,"foreign":1}`)
	if err := writeAGYConfig(settingsPath, map[string]json.RawMessage{"statusLine": foreign}); err != nil {
		t.Fatal(err)
	}
	before := footer()
	for _, uninstall := range []bool{false, true} {
		configure(updated, uninstall)
		if got := footer(); !bytes.Equal(got, before) {
			t.Fatalf("operation with uninstall=%t changed the foreign footer: %s", uninstall, got)
		}
	}
}
