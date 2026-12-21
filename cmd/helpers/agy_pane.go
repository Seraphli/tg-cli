package helpers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/injector"
)

type AGYInputState int

const (
	AGYUnknown AGYInputState = iota
	AGYEmpty
	AGYDraft
	AGYTrust
	AGYLogin
	AGYPermission
	AGYWorking
	AGYCompacting
)

type AGYView struct {
	State      AGYInputState
	Mode       string
	Draft      string
	WorkDir    string
	Selection  string
	ToolAction string
	Media      bool

	managedContextFooter bool
}

var agyID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
var agyTitle = regexp.MustCompile(`(?:(?:^| )\[tg-cli-agy-mode:(plan|accept-edits|default)\] )?\[tg-cli-agy:([a-z_]+):([0-9a-fA-F-]*)\]$`)
var agyRule = regexp.MustCompile(`^─{12,}$`)
var agyTaskRow = regexp.MustCompile(`^● \[[0-9]{2}:[0-9]{2}:[0-9]{2}\] .+`)
var agyContextFooter = regexp.MustCompile(`^\S.* · Context (?:[0-9]+(?:\.[0-9])?%|—)$`)

const agyElapsed = `[0-9]+[hms](?:[ \x{00a0}]*[0-9]+[hms])*`

var agySpinner = regexp.MustCompile(`^[\x{2801}-\x{28ff}][ \x{00a0}]+\S.*(?:\.\.\.|…)(?:[ \x{00a0}]+` + agyElapsed + `)?$`)
var agyCompactSpinner = regexp.MustCompile(`^[\x{2801}-\x{28ff}][ \x{00a0}]+Compacting conversation(?:\.\.\.|…)` +
	`(?:[ \x{00a0}]+(?:` + agyElapsed + `|\(` + agyElapsed + `(?:[ \x{00a0}]+·[ \x{00a0}]+esc to cancel)?\)))?$`)
var agyQueuedRow = regexp.MustCompile(`^▸ \S.* \(alt\+m to send immediately\)$`)
var agyFirstStep = regexp.MustCompile(`^  ⎿  [✓●○–✗] \S.*$`)
var agyNextStep = regexp.MustCompile(`^     [✓●○–✗] \S.*$`)
var agyQueueFooter = regexp.MustCompile(`^Press up to edit queued messages(?:[ \t]+.*)?$`)

func ValidAGYID(id string) bool { return agyID.MatchString(id) }

func AGYConfigDir(home string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli")
}

func AGYTitleState(title string) (state, id string) {
	match := agyTitle.FindStringSubmatch(strings.TrimSpace(title))
	if len(match) == 0 {
		return "", ""
	}
	return match[2], match[3]
}

// AGYTitleMode returns the optional native mode preceding the AGY identity marker.
func AGYTitleMode(title string) string {
	match := agyTitle.FindStringSubmatch(strings.TrimSpace(title))
	if len(match) == 0 {
		return ""
	}
	return match[1]
}

var ErrAGYLogin = errors.New("Sign in to Antigravity on the host, then retry.")
var ErrAGYNotReady = errors.New("Antigravity cannot accept input yet. Wait for its input box and retry.")

func IsAGYTarget(sessions *stores.SessionStateStore, tmux string) bool {
	if sessions != nil {
		if info := sessions.FindInfoByTarget(tmux); info != nil && info.Backend == "agy" {
			return true
		}
	}
	return GetPaneCommand(tmux) == "agy"
}

func agyManualInputAllowed(state AGYInputState, text string, hasPermission bool) bool {
	if state != AGYUnknown && state != AGYPermission {
		return false
	}
	if hasPermission || state == AGYPermission {
		return utf8.RuneCountInString(text) == 1
	}
	return state == AGYUnknown
}

// injectAGYManual forwards native UI input without starting a model submission.
// The native observer, not the typed key, owns the pending permission's outcome.
func injectAGYManual(target injector.TmuxTarget, text string, submit bool, pending *stores.PendingWaitStore) error {
	return injector.WithInjectLock(target, func() error {
		view, err := ReadAGYView(target)
		if err != nil {
			return err
		}
		tmux := injector.FormatTarget(target)
		if GetPaneCommand(tmux) != "agy" {
			return errors.New("The Antigravity pane is no longer available.")
		}
		if view.State == AGYLogin {
			return ErrAGYLogin
		}
		snapshot, hasPending := pending.FindByTmuxTarget(tmux)
		if hasPending && snapshot.ToolName == "AskUserQuestion" || !agyManualInputAllowed(view.State, text, hasPending) {
			return ErrAGYNotReady
		}
		if utf8.RuneCountInString(text) == 1 {
			return injector.SendKeys(target, "-l", "--", text)
		}
		return injector.PasteLocked(target, text, submit)
	})
}

func injectAGY(target injector.TmuxTarget, text string, media *stores.InjectItem, submit bool) error {
	return injector.WithInjectLock(target, func() error {
		view, err := ReadAGYView(target)
		if err != nil {
			return err
		}
		if view.State == AGYLogin {
			return ErrAGYLogin
		}
		if view.State != AGYEmpty {
			return ErrAGYNotReady
		}
		if media != nil {
			for i, path := range media.Paths {
				if i > 0 {
					path = " " + path
				}
				if err := injector.PasteLocked(target, path, false); err != nil {
					return err
				}
			}
			if text != "" {
				text = "\n" + text
			}
		}
		if text != "" {
			if err := injector.PasteLocked(target, text, false); err != nil {
				return err
			}
		}
		view, err = ReadAGYView(target)
		if err != nil {
			return err
		}
		if view.State != AGYDraft || text != "" && !strings.Contains(agyNormalizedDraft(view.Draft), agyNormalizedDraft(text)) {
			return fmt.Errorf("Antigravity did not show the pasted input")
		}
		if submit {
			if err := injector.SendKeys(target, "Enter"); err != nil {
				return fmt.Errorf("%w: %v", injector.ErrSubmitAfterPaste, err)
			}
		}
		return nil
	})
}

func agyNormalizedDraft(text string) string {
	return strings.Join(strings.Fields(text), "")
}

func ReadAGYView(target injector.TmuxTarget) (AGYView, error) {
	if GetPaneCommand(injector.FormatTarget(target)) != "agy" {
		return AGYView{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	content, err := injector.CaptureViewport(ctx, target)
	if err != nil {
		return AGYView{}, err
	}
	return ParseAGYView(content), nil
}

// AGYInputReady reports whether the Antigravity input box is empty and ready for input.
func AGYInputReady(tmuxTarget string) bool {
	target, err := injector.ParseTarget(tmuxTarget)
	if err != nil {
		return false
	}
	view, err := ReadAGYView(target)
	return err == nil && view.State == AGYEmpty
}

func ParseAGYView(content string) AGYView {
	lines := strings.Split(strings.TrimRight(content, " \r\n\t"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \r\t")
	}
	// UI prompts append these controls below the transcript and composer.
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-18; i-- {
		line := strings.TrimSpace(lines[i])
		switch {
		case line == "Do you trust the contents of this project?":
			tail := strings.Join(lines[i+1:], "\n")
			if !strings.Contains(tail, "Yes, I trust this folder") ||
				!strings.Contains(tail, "No, exit") || !strings.Contains(tail, "enter Confirm") {
				continue
			}
			for j := i - 1; j >= 0 && j >= i-10; j-- {
				if strings.TrimSpace(lines[j]) == "Accessing workspace:" {
					path := strings.Join(lines[j+1:i], "")
					return AGYView{State: AGYTrust, WorkDir: strings.TrimSpace(path), Selection: agySelected(lines[i+1:])}
				}
			}
		case line == "Select login method:":
			tail := strings.Join(lines[i+1:], "\n")
			if (strings.Contains(tail, "Google OAuth") || strings.Contains(tail, "Continue with Google")) &&
				strings.Contains(strings.Join(lines[:i], "\n"), "You are currently not signed in.") {
				return AGYView{State: AGYLogin}
			}
		case strings.HasPrefix(line, "Allow ") || strings.HasPrefix(line, "Run this command"):
			tail := strings.Join(lines[i+1:], "\n")
			nativeCancel := strings.Contains(tail, "esc to cancel")
			if !strings.Contains(tail, "1. Yes") || !strings.Contains(tail, "2. No") ||
				(!nativeCancel && !agyContextApproval(lines[i+1:])) {
				continue
			}
			start := i
			for start > 0 && !agyRule.MatchString(strings.TrimSpace(lines[start-1])) {
				start--
			}
			action := strings.TrimSpace(strings.Join(lines[start:i], "\n"))
			if !nativeCancel && (start == 0 || action == "") {
				continue
			}
			return AGYView{State: AGYPermission, ToolAction: action, Selection: agySelected(lines[i+1:])}
		}
	}
	isRule := func(line string) bool {
		return agyRule.MatchString(strings.TrimSpace(line))
	}
	var footerLines []string
	end := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if isRule(lines[i]) {
			if end < 0 {
				end = i
				continue
			}
			if i+1 == end {
				break
			}
			first := strings.TrimSpace(lines[i+1])
			if first != ">" && !strings.HasPrefix(first, "> ") {
				// Only the native task list can separate the composer from the footer.
				if footerLines != nil {
					break
				}
				below := lines[end+1:]
				if len(below) > 2 || slices.ContainsFunc(below, isRule) ||
					(!agyHasContextFooter(below) && !strings.Contains(strings.Join(below, " "), "task(s) · /tasks")) ||
					slices.ContainsFunc(lines[i+1:end], func(row string) bool {
						return !agyTaskRow.MatchString(strings.TrimSpace(row))
					}) {
					break
				}
				footerLines = below
				end = i
				continue
			}
			if footerLines == nil {
				footerLines = lines[end+1:]
			}
			if slices.ContainsFunc(footerLines, isRule) {
				break
			}
			draft := strings.TrimSpace(strings.TrimPrefix(first, ">"))
			mode := "default"
			footer := strings.Join(footerLines, " ")
			contextFooter := agyHasContextFooter(footerLines)
			if len(footerLines) > 2 && !(strings.HasPrefix(draft, "/") && strings.Contains(footer, "tab Complete")) {
				break
			}
			if state := agyActivityAboveComposer(lines[:i], strings.TrimSpace(footer), contextFooter); state != AGYUnknown {
				return AGYView{State: state}
			}
			switch {
			case strings.Contains(footer, "accept-edits ·") ||
				(contextFooter && end == i+2 && draft == "Accept-edits mode: file edits auto-approved (shift+tab to cycle)"):
				mode = "acceptEdits"
				if draft == "Accept-edits mode: file edits auto-approved (shift+tab to cycle)" {
					draft = ""
				}
			case strings.Contains(footer, "plan ·") ||
				(contextFooter && end == i+2 && draft == "Plan mode: research & plan only (shift+tab to cycle)"):
				mode = "plan"
				if draft == "Plan mode: research & plan only (shift+tab to cycle)" {
					draft = ""
				}
			}
			if end > i+2 {
				draft = strings.TrimSpace(draft + "\n" + strings.Join(lines[i+2:end], "\n"))
			}
			if mode == "default" && (contextFooter || strings.Contains(footer, "? for shortcuts")) &&
				draft == "Auto mode: edits & safe commands auto-approved (shift+tab to cycle)" {
				draft = ""
			}
			media := i > 0 && strings.Contains(lines[i-1], "media attached (")
			if draft != "" || media {
				return AGYView{State: AGYDraft, Mode: mode, Draft: draft, Media: media, managedContextFooter: contextFooter}
			}
			return AGYView{State: AGYEmpty, Mode: mode, managedContextFooter: contextFooter}
		}
	}
	return AGYView{}
}

func agyHasContextFooter(lines []string) bool {
	return len(lines) == 1 && agyContextFooter.MatchString(strings.TrimSpace(lines[0]))
}

func agyPermMode(target injector.TmuxTarget, view AGYView) string {
	if view.managedContextFooter {
		title, _ := injector.GetPaneTitle(target)
		switch mode := AGYTitleMode(title); mode {
		case "accept-edits":
			return "acceptEdits"
		case "plan", "default":
			return mode
		}
	}
	return view.Mode
}

func agyContextApproval(lines []string) bool {
	var rows []string
	for _, line := range lines {
		if row := strings.TrimSpace(line); row != "" {
			rows = append(rows, row)
		}
	}
	if len(rows) != 4 || rows[2] != "↑/↓ Navigate" || !agyHasContextFooter(rows[3:]) {
		return false
	}
	yes, yesSelected := strings.CutPrefix(rows[0], "> ")
	no, noSelected := strings.CutPrefix(rows[1], "> ")
	return yesSelected != noSelected && strings.HasPrefix(yes, "1. Yes,") && strings.HasPrefix(no, "2. No,")
}

func agyActivityAboveComposer(lines []string, footer string, contextFooter bool) AGYInputState {
	// Only consume native controls directly adjacent to the current composer.
	spinner := len(lines) - 1
	for spinner >= 0 && agyQueuedRow.MatchString(lines[spinner]) {
		spinner--
	}
	queued := spinner < len(lines)-1

	// A continuation row is valid only with its native checklist header.
	lastStep := spinner
	for spinner >= 0 && agyNextStep.MatchString(lines[spinner]) {
		spinner--
	}
	checklist := spinner >= 0 && agyFirstStep.MatchString(lines[spinner])
	if checklist {
		spinner--
	} else if spinner != lastStep {
		return AGYUnknown
	}
	if spinner >= 0 && strings.HasPrefix(lines[spinner], "└ Tip:") {
		spinner--
	}
	if spinner < 0 {
		return AGYUnknown
	}

	line := lines[spinner]
	footerCancels := strings.HasPrefix(footer, "esc to cancel")
	if agyCompactSpinner.MatchString(line) {
		if !checklist && (footerCancels || strings.HasSuffix(line, "esc to cancel)")) {
			return AGYCompacting
		}
		return AGYUnknown
	}
	queueFooter := queued && agyQueueFooter.MatchString(footer)
	if agySpinner.MatchString(line) && (footerCancels || contextFooter || queueFooter) {
		return AGYWorking
	}
	return AGYUnknown
}

func agySelected(lines []string) string {
	for _, line := range lines {
		if text, ok := strings.CutPrefix(strings.TrimSpace(line), "> "); ok {
			return text
		}
	}
	return ""
}

func CanonicalAGYWorkDir(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("Antigravity working directory is unknown")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

func WaitAGYReady(target injector.TmuxTarget, dir, id string, allowTrust bool) error {
	return injector.WithInjectLock(target, func() error {
		return waitAGYReady(target, dir, id, allowTrust)
	})
}

func waitAGYReady(target injector.TmuxTarget, dir, id string, allowTrust bool) error {
	var trusted bool
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		view, err := ReadAGYView(target)
		if err != nil {
			return err
		}
		switch view.State {
		case AGYLogin:
			return ErrAGYLogin
		case AGYEmpty:
			if id == "" {
				return nil
			}
			title, _ := injector.GetPaneTitle(target)
			_, sid := AGYTitleState(title)
			if id == sid {
				return nil
			}
		case AGYTrust:
			if !allowTrust || trusted {
				break
			}
			err := func() error {
				current, err := ReadAGYView(target)
				if err != nil {
					return err
				}
				shown, _ := CanonicalAGYWorkDir(current.WorkDir)
				inPane, _ := CanonicalAGYWorkDir(GetPaneCWD(injector.FormatTarget(target)))
				if current.State != AGYTrust || shown != dir || inPane != dir || current.Selection != "Yes, I trust this folder" {
					return fmt.Errorf("Antigravity workspace trust prompt changed")
				}
				return injector.SendKeys(target, "Enter")
			}()
			if err != nil {
				return err
			}
			trusted = true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("Antigravity did not reach its input box")
}

func AGYTranscriptPath(id string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(AGYConfigDir(home), "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
}

func SwitchAGYMode(target injector.TmuxTarget, desired string) (string, error) {
	var mode string
	err := injector.WithInjectLock(target, func() error {
		for n := 0; n <= 3; n++ {
			view, err := ReadAGYView(target)
			if err != nil {
				return err
			}
			if view.State != AGYEmpty {
				return fmt.Errorf("wait for an empty Antigravity input box and resolve any open approval before switching")
			}
			mode = agyPermMode(target, view)
			if mode == desired {
				return nil
			}
			if n == 3 || (desired != "default" && desired != "acceptEdits" && desired != "plan") {
				break
			}
			if err := injector.SendKeys(target, "BTab"); err != nil {
				return err
			}
			if _, changed := pollViewport(target, time.Second, func(pane string) bool {
				next := ParseAGYView(pane)
				return next.State == AGYEmpty && agyPermMode(target, next) != mode
			}); !changed {
				return fmt.Errorf("Antigravity did not change from mode %s", mode)
			}
		}
		return fmt.Errorf("Antigravity mode %q is unavailable (current: %s)", desired, mode)
	})
	return mode, err
}

// IsAGYCompactCommand reports whether text starts with the AGY /compact command.
func IsAGYCompactCommand(text string) bool {
	if !strings.HasPrefix(text, "/compact") {
		return false
	}
	return strings.Fields(text)[0] == "/compact"
}
