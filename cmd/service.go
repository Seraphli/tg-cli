package cmd

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/spf13/cobra"
)

var serviceDebug bool

var ServiceCmd = &cobra.Command{
	Use:   "service",
	Short: "Manage systemd user service",
}

func init() {
	ServiceCmd.AddCommand(serviceInstallCmd)
	ServiceCmd.AddCommand(serviceUninstallCmd)
	ServiceCmd.AddCommand(serviceStartCmd)
	ServiceCmd.AddCommand(serviceStopCmd)
	ServiceCmd.AddCommand(serviceRestartCmd)
	ServiceCmd.AddCommand(serviceStatusCmd)
	ServiceCmd.AddCommand(serviceUpgradeCmd)
	serviceInstallCmd.Flags().BoolVar(&serviceDebug, "debug", false, "Enable debug logging")
}

func serviceName() string {
	if config.ConfigDir == "" {
		return "tg-cli"
	}
	base := filepath.Base(config.ConfigDir)
	if base == ".tg-cli" {
		return "tg-cli"
	}
	return "tg-cli-" + base
}

// installBinPath returns the path where the service binary should be installed.
func installBinPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin", "tg-cli")
}

func unitFilePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "systemd", "user", serviceName()+".service")
}

const unitTemplate = `[Unit]
Description=tg-cli Telegram Bot{{if ne .ConfigDir ""}} ({{.ConfigDir}}){{end}}
After=network-online.target

[Service]
Type=simple
ExecStart={{.ExecStart}}
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`

// copyFile copies src to dst with the given permissions.
func copyFile(src, dst string) error {
	os.MkdirAll(filepath.Dir(dst), 0755)
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	out.Close()
	os.Chmod(tmp, 0755)
	return os.Rename(tmp, dst)
}

// fileMD5 returns the hex md5 of the file at path, or "unknown" if it cannot be read.
func fileMD5(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

var serviceInstallCmd = &cobra.Command{
	Use:   "install",
	Short: "Install systemd user service",
	Run: func(cmd *cobra.Command, args []string) {
		exePath, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to get executable path: %v\n", err)
			os.Exit(1)
		}
		exePath, _ = filepath.Abs(exePath)
		binPath := installBinPath()
		fmt.Printf("Copying binary to %s...\n", binPath)
		if err := copyFile(exePath, binPath); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to copy binary: %v\n", err)
			os.Exit(1)
		}
		execStart := binPath + " bot"
		if config.ConfigDir != "" {
			execStart = binPath + " --config-dir " + config.ConfigDir + " bot"
		}
		if serviceDebug {
			execStart += " --debug"
		}
		unitPath := unitFilePath()
		os.MkdirAll(filepath.Dir(unitPath), 0755)
		tmpl, _ := template.New("unit").Parse(unitTemplate)
		f, err := os.Create(unitPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create unit file: %v\n", err)
			os.Exit(1)
		}
		tmpl.Execute(f, map[string]string{
			"ExecStart": execStart,
			"ConfigDir": config.ConfigDir,
		})
		f.Close()
		systemctl("daemon-reload")
		systemctl("enable", serviceName())
		fmt.Printf("Service %s (v%s) installed at %s\n", serviceName(), Version, unitPath)
	},
}

var serviceUninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Uninstall systemd user service",
	Run: func(cmd *cobra.Command, args []string) {
		name := serviceName()
		systemctl("stop", name)
		systemctl("disable", name)
		os.Remove(unitFilePath())
		systemctl("daemon-reload")
		os.Remove(installBinPath())
		fmt.Printf("Service %s uninstalled\n", name)
	},
}

var serviceStartCmd = &cobra.Command{
	Use:   "start",
	Short: "Start service",
	Run:   func(cmd *cobra.Command, args []string) { systemctl("start", serviceName()) },
}

var serviceStopCmd = &cobra.Command{
	Use:   "stop",
	Short: "Stop service",
	Run:   func(cmd *cobra.Command, args []string) { systemctl("stop", serviceName()) },
}

var serviceRestartCmd = &cobra.Command{
	Use:   "restart",
	Short: "Restart service",
	Run:   func(cmd *cobra.Command, args []string) { systemctl("restart", serviceName()) },
}

var serviceStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show service status",
	Run:   func(cmd *cobra.Command, args []string) { systemctl("status", serviceName()) },
}

var serviceUpgradeCmd = &cobra.Command{
	Use:   "upgrade",
	Short: "Rebuild binary and restart service",
	Run: func(cmd *cobra.Command, args []string) {
		binPath := installBinPath()
		if _, err := os.Stat(unitFilePath()); err != nil {
			fmt.Fprintf(os.Stderr, "Service not installed: %v\n", err)
			os.Exit(1)
		}
		tmpBin := binPath + ".build"
		cwd, _ := os.Getwd()
		fmt.Printf("Building from %s...\n", cwd)
		buildCmd := exec.Command("go", "build", "-o", tmpBin)
		buildCmd.Stdout = os.Stdout
		buildCmd.Stderr = os.Stderr
		if err := buildCmd.Run(); err != nil {
			os.Remove(tmpBin)
			fmt.Fprintf(os.Stderr, "Build failed: %v\n", err)
			os.Exit(1)
		}
		// md5 of the old installed binary (read before stop/replace) and the freshly built one
		oldMD5 := fileMD5(binPath)
		newMD5 := fileMD5(tmpBin)
		fmt.Printf("Built binary md5: %s\n", newMD5)
		// Read old version from installed binary
		oldVersion := "unknown"
		if oldVerBytes, err := exec.Command(binPath, "--version").Output(); err == nil {
			oldVersion = strings.TrimSpace(string(oldVerBytes))
			if parts := strings.Fields(oldVersion); len(parts) >= 3 {
				oldVersion = parts[len(parts)-1]
			}
		}
		// Read new version from freshly built binary
		newVersion := "unknown"
		if newVerBytes, err := exec.Command(tmpBin, "--version").Output(); err == nil {
			newVersion = strings.TrimSpace(string(newVerBytes))
			if parts := strings.Fields(newVersion); len(parts) >= 3 {
				newVersion = parts[len(parts)-1]
			}
		}
		// Read existing unit file to preserve debug flag
		unitData, _ := os.ReadFile(unitFilePath())
		hasDebug := strings.Contains(string(unitData), "--debug")
		fmt.Printf("Upgrading from v%s (md5: %s) to v%s (md5: %s)\n", oldVersion, oldMD5, newVersion, newMD5)
		// Write upgrade sentinel before stopping so hooks can detect the in-progress state
		flagPath := config.UpgradeFlagPath()
		os.WriteFile(flagPath, []byte(fmt.Sprintf("%d", time.Now().Unix())), 0644)
		defer os.Remove(flagPath)
		fmt.Println("Stopping service...")
		systemctl("stop", serviceName())
		fmt.Printf("Replacing %s (md5: %s → %s)...\n", binPath, oldMD5, newMD5)
		if err := os.Rename(tmpBin, binPath); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to replace binary: %v\n", err)
			os.Exit(1)
		}
		os.Chmod(binPath, 0755)
		// Regenerate unit file preserving debug flag
		execStart := binPath + " bot"
		if config.ConfigDir != "" {
			execStart = binPath + " --config-dir " + config.ConfigDir + " bot"
		}
		if hasDebug {
			execStart += " --debug"
		}
		unitPath := unitFilePath()
		tmpl, _ := template.New("unit").Parse(unitTemplate)
		f, err := os.Create(unitPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to create unit file: %v\n", err)
			os.Exit(1)
		}
		tmpl.Execute(f, map[string]string{
			"ExecStart": execStart,
			"ConfigDir": config.ConfigDir,
		})
		f.Close()
		systemctl("daemon-reload")
		home, _ := os.UserHomeDir()
		claudeSettingsPath := filepath.Join(home, ".claude", "settings.json")
		if err := MigrateClaudeSettings(claudeSettingsPath); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: settings migration failed: %v\n", err)
		}
		// Apply Codex hook setup/migration so upgrades stay consistent with `tg-cli setup`
		// (codex_hooks -> hooks in CODEX_HOME/config.toml + re-register hooks.json).
		port := 12500
		if creds, err := config.LoadCredentials(); err == nil && creds.Port != 0 {
			port = creds.Port
		}
		hookCommand := fmt.Sprintf("%s hook --port %d", binPath, port)
		if config.ConfigDir != "" {
			hookCommand = fmt.Sprintf("%s --config-dir %s hook --port %d", binPath, config.ConfigDir, port)
		}
		if err := InstallCodexHooks(home, hookCommand); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: codex hooks migration failed: %v\n", err)
		}
		if err := InstallCCHooks(claudeSettingsPath, hookCommand); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: CC hooks sync failed: %v\n", err)
		}
		if err := migrateAGYSettings(home, binPath); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: AGY settings migration failed: %v\n", err)
		}
		if err := InstallPiExtension(home, port); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: pi extension sync failed: %v\n", err)
		}
		fmt.Println("Starting service...")
		systemctl("start", serviceName())
		// Poll /health until the new bot is ready (up to 30s), then remove upgrade flag
		healthURL := fmt.Sprintf("http://127.0.0.1:%d/health", port)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := http.Get(healthURL)
			if err == nil && resp.StatusCode == 200 {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				fmt.Printf("Service healthy: %s\n", strings.TrimSpace(string(body)))
				break
			}
			if resp != nil {
				resp.Body.Close()
			}
			time.Sleep(1 * time.Second)
		}
		os.Remove(flagPath)
		fmt.Printf("Upgrade complete (v%s)\n", newVersion)
	},
}

func systemctl(args ...string) {
	allArgs := append([]string{"--user"}, args...)
	c := exec.Command("systemctl", allArgs...)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Run()
}
