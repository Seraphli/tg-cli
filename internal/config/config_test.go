package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppConfigCacheFollowsConfigPath(t *testing.T) {
	dirA, dirB, dirC := t.TempDir(), t.TempDir(), t.TempDir()
	originalDir, originalSnapshot := ConfigDir, appConfigCache.Load()
	t.Cleanup(func() {
		ConfigDir = originalDir
		appConfigCache.Store(originalSnapshot)
	})

	checkLoad := func(want int) AppConfig {
		t.Helper()
		cfg, err := LoadAppConfig()
		if err != nil {
			t.Fatalf("LoadAppConfig() in %s: %v", ConfigDir, err)
		}
		if cfg.RichMaxRunes != want {
			t.Fatalf("LoadAppConfig() in %s returned RichMaxRunes %d, want %d", ConfigDir, cfg.RichMaxRunes, want)
		}
		return cfg
	}

	pathB := filepath.Join(dirB, "config.json")
	if err := os.WriteFile(pathB, []byte(`{"richMaxRunes":650}`), 0644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Unix(1_000_000, 0)
	if err := os.Chtimes(pathB, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	ConfigDir = dirA
	if err := SaveAppConfig(AppConfig{RichMaxRunes: 450}); err != nil {
		t.Fatal(err)
	}
	checkLoad(450)

	ConfigDir = dirB
	checkLoad(650)

	ConfigDir = dirC
	if got, want := checkLoad(30000).DefaultWorkDir, filepath.Join(dirC, "workspace"); got != want {
		t.Fatalf("DefaultWorkDir = %q, want %q", got, want)
	}
	pathC := GetConfigPath()
	if err := os.WriteFile(pathC, []byte(`{"richMaxRunes":850}`), 0644); err != nil {
		t.Fatal(err)
	}
	checkLoad(850)
	if err := os.Remove(pathC); err != nil {
		t.Fatal(err)
	}
	checkLoad(30000)

	ConfigDir = dirA
	UpdateAppConfigCache(AppConfig{RichMaxRunes: 750})
	checkLoad(750)
	cfg, err := ReloadAppConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RichMaxRunes != 450 {
		t.Fatalf("ReloadAppConfig() returned RichMaxRunes %d, want 450", cfg.RichMaxRunes)
	}
}

// ArchiveEnabled defaults to ON when the pointer is nil (absent key) or explicitly true, and OFF only
// when explicitly false. The bot reads config at startup, so this toggle must be resolvable in-process
// (an E2E config-flip cannot re-enable/disable a running bot).
func TestArchiveEnabled(t *testing.T) {
	on, off := true, false
	cases := []struct {
		name string
		ptr  *bool
		want bool
	}{
		{"nil defaults on", nil, true},
		{"explicit true", &on, true},
		{"explicit false", &off, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (AppConfig{MessageArchiveEnabled: tc.ptr}).ArchiveEnabled(); got != tc.want {
				t.Errorf("ArchiveEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// BusyIndicatorEnabled defaults to ON when the pointer is nil (absent key) or explicitly true, and
// OFF only when explicitly set false.
func TestBusyIndicatorEnabled(t *testing.T) {
	on, off := true, false
	cases := []struct {
		name string
		ptr  *bool
		want bool
	}{
		{"nil defaults on", nil, true},
		{"explicit true", &on, true},
		{"explicit false", &off, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := (AppConfig{BusyIndicator: tc.ptr}).BusyIndicatorEnabled(); got != tc.want {
				t.Errorf("BusyIndicatorEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}
