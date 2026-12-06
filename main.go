package main

import (
	"fmt"
	"os"

	"github.com/Seraphli/tg-cli/cmd"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/spf13/cobra"
)

var configDir string

func main() {
	rootCmd := &cobra.Command{
		Use:   "tg-cli",
		Short: "Telegram bot for remote control of Claude Code",
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			config.ConfigDir = configDir
		},
	}
	rootCmd.Version = version
	cmd.Version = version
	rootCmd.PersistentFlags().StringVar(&configDir, "config-dir", "", "Configuration directory (default ~/.tg-cli/)")
	rootCmd.AddCommand(cmd.BotCmd)
	rootCmd.AddCommand(cmd.HookCmd)
	rootCmd.AddCommand(cmd.SetupCmd)
	rootCmd.AddCommand(cmd.ServiceCmd)
	rootCmd.AddCommand(cmd.VoiceCmd)
	rootCmd.AddCommand(cmd.StatuslineCmd)
	rootCmd.AddCommand(cmd.SendFileCmd)
	rootCmd.AddCommand(cmd.CronCmd)
	rootCmd.AddCommand(cmd.SessionCmd)
	rootCmd.AddCommand(cmd.RouteCmd)
	rootCmd.AddCommand(cmd.ReloadCmd)
	rootCmd.AddCommand(cmd.MailboxCmd)
	rootCmd.AddCommand(cmd.TmuxManageCmd)
	rootCmd.AddCommand(cmd.TmuxHookCmd)
	rootCmd.AddCommand(cmd.UsageCmd)
	rootCmd.SetArgs(cmd.NormalizeStatuslineArgs(os.Args[1:]))
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
