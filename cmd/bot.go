package cmd

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Seraphli/tg-cli/cmd/api"
	"github.com/Seraphli/tg-cli/cmd/handlers"
	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/hooks"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/archive"
	"github.com/Seraphli/tg-cli/internal/config"
	"github.com/Seraphli/tg-cli/internal/injector"
	"github.com/Seraphli/tg-cli/internal/logger"
	"github.com/Seraphli/tg-cli/internal/markdown"
	"github.com/Seraphli/tg-cli/internal/pairing"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	tele "gopkg.in/telebot.v3"
)

func startTypingLoop(ctx context.Context, bs *BotState) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if routes, err := config.LoadRoutes(); err == nil {
				typingTick(bs, &routes)
			}
		}
	}
}

// typingTick is one 3s tick: it reads the stored busy state of every session (written by the 1s busy loop,
// no tmux call). A working, waiting or compacting session gets Telegram's typing action again (it lasts 5s at
// most per the Bot API); an idle session with queued items starts flushInjectQueue.
func typingTick(bs *BotState, routes *config.Routes) {
	for _, info := range bs.SessionState.All() {
		if state, _ := bs.HookRunning.GetBusyState(info.TmuxTarget); state == stores.BusyIdle {
			typingLog("tick: target=%s paneRunning=false sent=false", info.TmuxTarget)
			if bs.InjectQueue.HasItems(info.TmuxTarget) {
				// R10-item2: run flushInjectQueue in a PLAIN goroutine (NOT DispatchAsync onto the Hook
				// FIFO). flushInjectQueue -> deliverInjectQueue -> SafeInjectText does a synchronous
				// inject:safe Dispatch onto the SAME per-session Hook FIFO; running it ON that FIFO
				// self-deadlocks. Off the FIFO the ArmRoute exactly-once claim still prevents double-inject.
				go flushInjectQueue(bs, info.TmuxTarget, "")
			}
			continue
		}
		typingLog("tick: target=%s paneRunning=true sending=true", info.TmuxTarget)
		go sendTypingForTarget(bs.Bot, info, routes, nil)
	}
}

var BotCmd = &cobra.Command{
	Use:   "bot",
	Short: "Start the Telegram bot with hook HTTP server",
	Run:   runBot,
}

var Version string

var (
	debugFlag      bool
	portFlag       int
	tmuxServerFlag string
)

func init() {
	BotCmd.Flags().BoolVar(&debugFlag, "debug", false, "Enable debug mode")
	BotCmd.Flags().IntVar(&portFlag, "port", 0, "HTTP server port (overrides config)")
	BotCmd.Flags().StringVar(&tmuxServerFlag, "tmux-server", "", "tmux server socket name (-L flag)")
}

func authMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip auth for hook and pending paths (CC hooks don't send auth)
		if strings.HasPrefix(r.URL.Path, "/hook/") || strings.HasPrefix(r.URL.Path, "/pending/") {
			next.ServeHTTP(w, r)
			return
		}
		// Skip auth for localhost requests
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if host == "127.0.0.1" || host == "::1" {
			next.ServeHTTP(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// initMessageArchive opens the SQLite message archive when enabled. It returns nil (touching no disk)
// when the toggle is off, and nil (with a logged warning) when the archive fails to open — an optional
// feature must never block bot startup.
func initMessageArchive(cfg config.AppConfig, dbPath string) *archive.Archive {
	if !cfg.ArchiveEnabled() {
		return nil
	}
	a, err := archive.New(dbPath)
	if err != nil {
		logger.Warn("message archive disabled: " + err.Error())
		return nil
	}
	return a
}

func runBot(cmd *cobra.Command, args []string) {
	startTime := time.Now()
	if tmuxServerFlag != "" {
		injector.ServerName = tmuxServerFlag
	}
	logPath := filepath.Join(config.GetConfigDir(), "bot.log")
	logger.Init(logPath, debugFlag)
	initTypingLog(config.GetConfigDir())
	if err := config.MigrateRoutes(); err != nil {
		logger.Error("Bindings migration failed, credentials.json is untouched: " + err.Error())
		fmt.Fprintf(os.Stderr, "Bindings migration failed, credentials.json is untouched: %v\n", err)
		os.Exit(1)
	}
	if err := config.Hold(); err != nil {
		logger.Error("Failed to load credentials or routes: " + err.Error())
		fmt.Fprintf(os.Stderr, "Failed to load credentials or routes: %v\n", err)
		os.Exit(1)
	}
	creds, _ := config.LoadCredentials() // Hold has read credentials.json: memory answers, no error
	if creds.BotToken == "" {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprintln(os.Stderr, "Bot token not found. Run interactively or set botToken in ~/.tg-cli/credentials.json")
			os.Exit(1)
		}
		fmt.Print("Enter your Telegram bot token (from @BotFather): ")
		reader := bufio.NewReader(os.Stdin)
		token, _ := reader.ReadString('\n')
		token = strings.TrimSpace(token)
		if token == "" {
			fmt.Fprintln(os.Stderr, "No token provided.")
			os.Exit(1)
		}
		creds.BotToken = token
		if err := config.SaveCredentials(creds); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to save credentials: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("Bot token saved.")
	}
	port := portFlag
	if port == 0 {
		port = creds.Port
	}
	if port == 0 {
		port = 12500
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = 30 * time.Second // dead-conn self-heal <=30s; NOT applied to upload bodies
	pollWatch := &pollWatchdog{}
	pollWatch.onResult(time.Now(), true, "") // seed lastSuccess so watchdog does not fire before first poll
	rt := telegramTransport(&pollStampRoundTripper{base: base, watch: pollWatch, now: time.Now})
	pref := tele.Settings{
		Token:  creds.BotToken,
		URL:    os.Getenv("TG_CLI_TELEGRAM_URL"),
		Poller: handlers.NewIncomingLogPoller(&handlers.RichReplyPoller{Timeout: 10 * time.Second}),
		Client: &http.Client{Timeout: 10 * time.Minute, Transport: rt},
	}
	bot, err := tele.NewBot(pref)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create bot: %v\n", err)
		os.Exit(1)
	}
	configDir := config.GetConfigDir()
	// Wire the SQLite message archive (Feature 1). LoadAppConfig returns defaults when the file is absent,
	// so an error here is a real read/parse failure → warn + disable, never panic (an optional feature must
	// not take down the bot). initMessageArchive returns nil when disabled or on an open error.
	if appCfg, appErr := config.LoadAppConfig(); appErr != nil {
		logger.Warn("LoadAppConfig failed; message archive disabled: " + appErr.Error())
	} else {
		helpers.Archive = initMessageArchive(appCfg, config.MessageDBPath())
	}
	defer func() {
		if cerr := helpers.Archive.Close(); cerr != nil {
			logger.Warn("message archive close: " + cerr.Error())
		}
	}()
	// Create BotState with all stores
	bs := &BotState{
		Bot:             bot,
		Port:            port,
		ConfigDir:       configDir,
		Pages:           stores.NewPageCacheStore(),
		SessionState:    stores.NewSessionStateStore(configDir),
		SessionCounts:   stores.NewSessionCountStore(),
		MergeBuffers:    stores.NewMergeBufferStore(configDir),
		InjectQueue:     stores.NewInjectQueueStore(configDir),
		InjectConfirm:   stores.NewInjectConfirmStore(),
		InjectRoute:     stores.NewInjectRouteStore(),
		CronJobs:        stores.NewCronJobStore(configDir),
		ReactionTracker: stores.NewReactionTrackerStore(),
		HookRunning:     stores.NewHookRunningStateStore(),
		StopCooldown:    stores.NewStopCooldownStore(),
		SessionWatch:    stores.NewSessionWatchStore(),
		ToolUseMsgs:     stores.NewToolUseMsgStore(),
		CommandStats:    stores.NewCommandStatsStore(configDir),
		SessionEvents:   stores.NewSessionEventStore(),
		MessageQueue:    stores.NewSessionEventStore(),
		MsgIDMap:        stores.NewMsgIDMap(),
		AtChannels:      stores.NewAtChannelStore(configDir),
		CompactTools:    stores.NewCompactToolStore(),
		Streams:         stores.NewStreamStore(),
		PendingWait:     stores.NewPendingWaitStore(),
		PendingMsgStore: stores.NewPendingMsgStore(),
		BusyStatus:      stores.NewBusyStatusStore(configDir),
	}
	helpers.FloodBackoff = helpers.NewFloodBackoffStore()
	helpers.FloatMarker = helpers.NewFloatMarkerStore()
	bs.SessionState.GetPaneCWD = helpers.GetPaneCWD
	if err := bs.CommandStats.LoadFromDisk(); err != nil {
		logger.Error(fmt.Sprintf("Failed to load command stats: %v", err))
	}
	// Define base bot commands in registration order (used as tiebreak and default).
	// New entries for /t, /reload, /r, /u, /p are included here.
	baseBotCommands := []tele.Command{
		{Text: "bot_start", Description: "Show welcome message"},
		{Text: "bot_pair", Description: "Pair this chat with the bot"},
		{Text: "bot_settings", Description: "Bot settings and management"},
		{Text: "bot_capture", Description: "Capture tmux pane content"},
		{Text: "bot_history", Description: "Show Antigravity session history"},
		{Text: "p", Description: "Capture tmux pane content"},
		{Text: "bot_escape", Description: "Send a raw Escape to the pane (any state)"},
		{Text: "stop", Description: "Interrupt the agent (Escape only while busy)"},
		{Text: "t", Description: "Interrupt the agent (Escape only while busy)"},
		{Text: "restart", Description: "Restart agent session (exit and resume)"},
		{Text: "rs", Description: "Restart agent session (exit and resume)"},
		{Text: "r", Description: "Restart agent session (exit and resume)"},
		{Text: "resume", Description: "Resume a previous Claude Code session"},
		{Text: "bot_new", Description: "Launch new Claude Code session"},
		{Text: "bot_usage", Description: "Show CC usage limits"},
		{Text: "u", Description: "Show CC usage limits"},
		{Text: "bot_merge", Description: "Merge multiple messages before sending"},
		{Text: "m", Description: "Merge multiple messages before sending"},
		{Text: "cu", Description: "Check for CC version updates"},
		{Text: "check_update", Description: "Check for CC version updates"},
		{Text: "bot_at", Description: "Open @ channel with another session"},
	}
	pinnedCommands := []string{"u", "t", "r", "p", "m"}
	customCmds := handlers.ScanCustomCommands()
	buildCommands := func() []tele.Command {
		return buildSortedCommands(baseBotCommands, pinnedCommands, bs.CommandStats.GetAll(), customCmds)
	}
	// Register known slash commands for markdown renderer
	cmds := make(map[string]bool)
	for k := range stores.CCBuiltinCommands {
		cmds[k] = true
	}
	for c := range customCmds {
		cmds[c] = true
	}
	markdown.SlashCommands = cmds
	bot.SetCommands(buildCommands())
	// Register all Telegram handlers
	handlers.Register(bs)
	// Scan pending directory to rebuild in-memory state after restart
	hookCB := hooks.Callbacks{
		ResolveChat: func(bs *BotState, t string) (*tele.Chat, string, int) {
			return helpers.ResolveChat(bs.SessionState, t)
		},
		ProcessTranscriptUpdates: processTranscriptUpdates,
		SendEventNotification:    deliverEventNotification,
		TypingLog:                typingLog,
		RouteInjectQueue:         routeInjectQueue,
		CheckSessionVersion:      checkSessionVersion,
		StreamFlush:              streamFlush,
		StreamFlushAwaitNewText:  streamFlushAwaitNewText,
		FlushStreamOp:            flushStreamOp,
	}
	managedSocket, err := injector.ManagedSocket()
	if err != nil {
		logger.Warn("Restoring sessions without a managed tmux socket: " + err.Error())
	}
	if err := restoreSessionState(bs, managedSocket); err != nil {
		logger.Error("Failed to restore session state: " + err.Error())
		fmt.Fprintf(os.Stderr, "Failed to restore session state: %v\n", err)
		os.Exit(1)
	}
	hooks.ScanPendingDir(bs, hookCB, handlers.ScanLaunchDir)
	bs.CronJobs.Load()
	mailbox.load()
	bs.AtChannels.Load()
	bs.MergeBuffers.Load()
	bs.BusyStatus.Load()
	// Startup sweep: delete or attempt-delete every persisted busy-status entry so stale status
	// messages from a previous process run are cleaned up on restart.
	for _, entry := range bs.BusyStatus.GetAll() {
		if entry.MsgID == 0 {
			// Crash-stale placeholder: no in-flight send and no live action claim; deleting lets the
			// next 1s tick Reserve+create fresh (else the route is permanently locked out).
			bs.BusyStatus.Delete(entry.ChatID, entry.TopicID)
			logger.Info(fmt.Sprintf("busy startup sweep: deleted stale placeholder chat=%d topic=%d", entry.ChatID, entry.TopicID))
			continue
		}
		busyMsg := &tele.Message{ID: entry.MsgID, Chat: &tele.Chat{ID: entry.ChatID}, ThreadID: entry.TopicID}
		if err := bot.Delete(busyMsg); err == nil || isErrNotFoundToDelete(err) {
			bs.BusyStatus.Delete(entry.ChatID, entry.TopicID)
			logger.Info(fmt.Sprintf("busy startup sweep: deleted status msg chat=%d topic=%d msg_id=%d", entry.ChatID, entry.TopicID, entry.MsgID))
		} else {
			logger.Warn(fmt.Sprintf("busy startup sweep: delete failed (will retry) chat=%d topic=%d msg_id=%d err=%v", entry.ChatID, entry.TopicID, entry.MsgID, err))
		}
	}
	// Compute the running binary's md5 once (used by /health and the startup log).
	binaryMD5 := "unknown"
	if exePath, err := os.Executable(); err == nil {
		if data, err := os.ReadFile(exePath); err == nil {
			h := md5.Sum(data)
			binaryMD5 = hex.EncodeToString(h[:])
		}
	}
	// Setup HTTP server
	mux := http.NewServeMux()
	hooks.Register(mux, bs, port, hookCB)
	api.Register(mux, bs)
	registerHealth(mux, startTime, binaryMD5)
	registerMailboxAPI(mux, bs)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	handler := http.Handler(mux)
	if creds.APIToken != "" {
		handler = authMiddleware(creds.APIToken, mux)
	}
	srv := &http.Server{Addr: addr, Handler: handler}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	// Periodic ticker: re-sort TG command menu based on usage stats when there are new counts
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !bs.CommandStats.IsDirty() {
					continue
				}
				if err := bs.CommandStats.SaveToDisk(); err != nil {
					logger.Error(fmt.Sprintf("Failed to save command stats: %v", err))
				}
				bot.SetCommands(buildCommands())
				logger.Info("Command menu re-sorted based on usage stats")
			}
		}
	}()
	// Periodic ticker: sweep undelivered terminal wait entries (Resolved but never collected by a
	// reconnecting hook) so PendingWaitStore does not leak entries until restart.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for _, uuid := range bs.PendingWait.SweepUndelivered(60) {
					bs.PendingWait.Remove(uuid)
					logger.Info(fmt.Sprintf("Swept undelivered pending wait entry: uuid=%s", uuid))
				}
			}
		}
	}()
	// Periodic ticker: sweep PendingMsgStore closed tombstones older than 60s.
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				bs.PendingMsgStore.Sweep(60 * time.Second)
			}
		}
	}()
	// Watchdog: warn when getUpdates has not succeeded for >60s (indicates a stalled long-poll connection).
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				if pollWatch.stale(now, 60*time.Second) {
					ls, la, le := pollWatch.snapshot()
					logger.Warn(fmt.Sprintf("getUpdates stall detected: lastSuccess=%s lastAttempt=%s lastErr=%q",
						ls.Format(time.RFC3339), la.Format(time.RFC3339), le))
				}
			}
		}
	}()
	defer stop()
	typingCtx, typingCancel := context.WithCancel(context.Background())
	defer typingCancel()
	go startTypingLoop(typingCtx, bs)
	go startCronLoop(typingCtx, bs)
	go startStreamLoop(typingCtx, bs)
	go startBusyIndicatorLoop(typingCtx, bs)
	go func() {
		<-ctx.Done()
		logger.Info("Received shutdown signal, stopping...")
		bot.Stop()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	go func() {
		logger.Info(fmt.Sprintf("Hook HTTP server listening on %s", addr))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error(fmt.Sprintf("HTTP server error: %v", err))
		}
	}()
	if term.IsTerminal(int(os.Stdin.Fd())) {
		go func() {
			reader := bufio.NewReader(os.Stdin)
			for {
				input, err := reader.ReadString('\n')
				if err != nil {
					break
				}
				input = strings.TrimSpace(input)
				if input == "" {
					continue
				}
				if pairing.ApprovePairingByCode(input) {
					fmt.Printf("Pairing approved for code: %s\n", input)
				} else {
					pending := pairing.ListPending()
					if len(pending) > 0 {
						fmt.Println("Pending pairing requests:")
						for _, p := range pending {
							fmt.Printf("  Code: %s, User: %s\n", p.Code, p.UserID)
						}
					} else {
						fmt.Printf("Unknown input: %s\n", input)
					}
				}
			}
		}()
	}
	// Fill empty route titles in the background. telebot has no ready callback and Raw does not need Start, so
	// this runs once the HTTP API goroutine is up; ctx is the signal context, so a shutdown stops the fill.
	go helpers.FillEmptyRouteTitles(ctx, bot)
	logger.Info(fmt.Sprintf("Starting tg-cli bot... version=%s binary_md5=%s", Version, binaryMD5))
	bot.Start()
}

// buildSortedCommands assembles the TG command menu with pinned entries first,
// then base commands sorted by usage count (desc, tiebreak by original registration order),
// then CC built-in commands, then CC custom commands.
func buildSortedCommands(base []tele.Command, pinned []string, counts map[string]int, customCmds map[string]stores.CustomCmd) []tele.Command {
	baseIndex := make(map[string]int, len(base))
	for i, cmd := range base {
		baseIndex[cmd.Text] = i
	}
	used := make(map[string]bool)
	var result []tele.Command
	for _, name := range pinned {
		if i, ok := baseIndex[name]; ok && !used[name] {
			result = append(result, base[i])
			used[name] = true
		}
	}
	type rankEntry struct {
		cmd   tele.Command
		count int
		index int
	}
	var remaining []rankEntry
	for i, cmd := range base {
		if used[cmd.Text] {
			continue
		}
		remaining = append(remaining, rankEntry{cmd: cmd, count: counts[cmd.Text], index: i})
	}
	sort.SliceStable(remaining, func(a, b int) bool {
		if remaining[a].count != remaining[b].count {
			return remaining[a].count > remaining[b].count
		}
		return remaining[a].index < remaining[b].index
	})
	for _, r := range remaining {
		result = append(result, r.cmd)
	}
	for name, desc := range stores.CCBuiltinCommands {
		result = append(result, tele.Command{Text: name, Description: desc})
	}
	for name, cmd := range customCmds {
		result = append(result, tele.Command{Text: name, Description: cmd.Desc})
	}
	return result
}
