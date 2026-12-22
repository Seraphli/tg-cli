package cmd

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/cmd/helpers"
	"github.com/Seraphli/tg-cli/cmd/stores"
	"github.com/Seraphli/tg-cli/internal/notify"
)

// feedStdin replaces os.Stdin with a pipe containing data and restores it on cleanup.
func feedStdin(t *testing.T, data string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, err = w.WriteString(data)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	origStdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = origStdin
		r.Close()
	})
}

// captureStdout replaces os.Stdout with a pipe to suppress output and restores it on cleanup.
func captureStdout(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStdout := os.Stdout
	os.Stdout = w
	t.Cleanup(func() {
		os.Stdout = origStdout
		w.Close()
		r.Close()
	})
	return r
}

// setTmpDir sets TMPDIR to dir and restores the original value on cleanup.
func setTmpDir(t *testing.T, dir string) {
	t.Helper()
	orig := os.Getenv("TMPDIR")
	os.Setenv("TMPDIR", dir)
	t.Cleanup(func() {
		os.Setenv("TMPDIR", orig)
	})
}

// TC5: statusline writes rate_limits and context_window fields to the context JSON file.
func TestRunStatusline_RateLimits(t *testing.T) {
	tmpDir := t.TempDir()
	setTmpDir(t, tmpDir)
	captureStdout(t)

	input := `{"session_id":"test-session","version":"1.0","context_window":{"context_window_size":200000,"current_usage":{"input_tokens":50000}},"rate_limits":{"five_hour":{"used_percentage":25,"resets_at":1780000000},"seven_day":{"used_percentage":8,"resets_at":1781000000}}}`
	feedStdin(t, input)

	if err := runStatusline(nil, nil); err != nil {
		t.Fatalf("runStatusline error: %v", err)
	}

	outPath := filepath.Join(tmpDir, "tg-cli", "context", "test-session.json")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("output file not found: %v", err)
	}

	var ctx map[string]interface{}
	if err := json.Unmarshal(data, &ctx); err != nil {
		t.Fatalf("invalid JSON in output: %v", err)
	}

	// Assert context_window_size is present
	if _, ok := ctx["context_window_size"]; !ok {
		t.Error("context_window_size missing from output")
	}

	// Assert current_usage is present
	if _, ok := ctx["current_usage"]; !ok {
		t.Error("current_usage missing from output")
	}

	// Assert rate_limits is present with correct nested values
	rlRaw, ok := ctx["rate_limits"]
	if !ok {
		t.Fatal("rate_limits missing from output")
	}
	rl, ok := rlRaw.(map[string]interface{})
	if !ok {
		t.Fatalf("rate_limits is not an object, got %T", rlRaw)
	}
	fiveHour, ok := rl["five_hour"].(map[string]interface{})
	if !ok {
		t.Fatal("rate_limits.five_hour missing or wrong type")
	}
	if pct, _ := fiveHour["used_percentage"].(float64); pct != 25 {
		t.Errorf("five_hour.used_percentage = %v, want 25", pct)
	}
	sevenDay, ok := rl["seven_day"].(map[string]interface{})
	if !ok {
		t.Fatal("rate_limits.seven_day missing or wrong type")
	}
	if pct, _ := sevenDay["used_percentage"].(float64); pct != 8 {
		t.Errorf("seven_day.used_percentage = %v, want 8", pct)
	}
}

// TC15: data written by runStatusline round-trips correctly through ReadStatuslineRateLimits.
func TestRunStatusline_TMPDIR(t *testing.T) {
	tmpDir := t.TempDir()
	setTmpDir(t, tmpDir)
	captureStdout(t)

	input := `{"session_id":"test-session","version":"1.0","context_window":{"context_window_size":200000,"current_usage":{"input_tokens":50000}},"rate_limits":{"five_hour":{"used_percentage":25,"resets_at":1780000000},"seven_day":{"used_percentage":8,"resets_at":1781000000}}}`
	feedStdin(t, input)

	if err := runStatusline(nil, nil); err != nil {
		t.Fatalf("runStatusline error: %v", err)
	}

	rl, err := helpers.ReadStatuslineRateLimits()
	if err != nil {
		t.Fatalf("ReadStatuslineRateLimits error: %v", err)
	}
	if rl.FiveHour == nil {
		t.Fatal("FiveHour is nil")
	}
	if rl.FiveHour.UsedPercentage != 25 {
		t.Errorf("FiveHour.UsedPercentage = %v, want 25", rl.FiveHour.UsedPercentage)
	}
}

// TC16: statusline writes context fields but omits rate_limits when not present in input.
func TestRunStatusline_NoRateLimits(t *testing.T) {
	tmpDir := t.TempDir()
	setTmpDir(t, tmpDir)
	captureStdout(t)

	input := `{"session_id":"test-session","version":"1.0","context_window":{"context_window_size":200000}}`
	feedStdin(t, input)

	if err := runStatusline(nil, nil); err != nil {
		t.Fatalf("runStatusline error: %v", err)
	}

	outPath := filepath.Join(tmpDir, "tg-cli", "context", "test-session.json")
	data, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("output file not found: %v", err)
	}

	var ctx map[string]interface{}
	if err := json.Unmarshal(data, &ctx); err != nil {
		t.Fatalf("invalid JSON in output: %v", err)
	}

	// context_window_size must be present
	if _, ok := ctx["context_window_size"]; !ok {
		t.Error("context_window_size missing from output")
	}

	// rate_limits must NOT be present
	if strings.Contains(string(data), "rate_limits") {
		t.Error("rate_limits should not be present when not in input, but found in output")
	}
}

func TestStatuslineDefaultCCPassthrough(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	stdout := captureStdout(t)
	input := "  {\"session_id\":\"passthrough\",\"context_window\":{}}\n"
	feedStdin(t, input)
	command := newStatuslineCommand()
	command.SetArgs([]string{})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if err := os.Stdout.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(stdout)
	if err != nil || string(output) != input {
		t.Fatalf("stdout = %q, error = %v, want %q", output, err, input)
	}
	if _, err := os.Stat(filepath.Join(os.TempDir(), "tg-cli", "context", "passthrough.json")); err != nil {
		t.Fatal(err)
	}
}

func TestAGYDraftRuntime(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	const sid = "01234567-89ab-cdef-0123-456789abcdef"
	cmd := newStatuslineCommand()
	cmd.SetIn(strings.NewReader(`{"agent_state":"draft","conversation_id":"` + sid + `","cycle_mode":"accept-edits",
		"model":{"id":"gemini-4-neon-xhigh","display_name":"Gemini 4 Neon (XHigh)","effort":"xhigh"}}`))
	cmd.SetOut(io.Discard)
	if err := runAGYStatusline(cmd, []string{"tg-cli-0123456789abcdef", ""}); err != nil {
		t.Fatal(err)
	}
	info := &stores.SessionInfo{Backend: "agy"}
	_, before, ok := helpers.ReadSessionContext(sid, info)
	if ok || before.Model != "Gemini 4 Neon (XHigh)" || before.Effort != "xhigh" || before.PermissionMode != "acceptEdits" {
		t.Fatalf("draft runtime: %+v, unexpected usage=%v", before, ok)
	}
	estimate := helpers.ContextUsage{Percent: 25, UsedTokens: 16000, WindowSize: 64000}
	if err := helpers.WriteAGYContextEstimate(sid, estimate, time.Now()); err != nil {
		t.Fatal(err)
	}
	usage, runtime, ok := helpers.ReadSessionContext(sid, info)
	if !ok || usage != estimate || runtime != before {
		t.Fatalf("estimate changed provenance or runtime: %+v %+v", usage, runtime)
	}
	got := helpers.FinalizeRichHTMLWithID(notify.BuildNotificationText(notify.NotificationData{
		Event: "Stop", Project: "demo", Runtime: runtime, ContextUsedPct: int(usage.Percent),
		ContextUsedTokens: usage.UsedTokens, ContextWindowSize: usage.WindowSize,
	}), 42)
	if !strings.Contains(got, "<summary>📋 C:25% (16.0k/64.0k) Gemini 4 Neon xH</summary>") {
		t.Fatalf("estimate lost draft model: %s", got)
	}
}

func TestStatuslineAGY(t *testing.T) {
	const group = "tg-cli-0123456789abcdef"
	const sid = "01234567-89ab-cdef-0123-456789abcdef"
	const input = `{"agent_state":"waiting","conversation_id":"` + sid + `"}`
	payloadCopy := filepath.Join(t.TempDir(), "stdin")
	prior := hex.EncodeToString([]byte("cat > " + agyShellArg(payloadCopy) + "; printf 'Custom   title\\n'"))
	for _, test := range []struct {
		name          string
		args          []string
		input         string
		want          string
		errorContains string
	}{
		{name: "new", args: []string{"--backend", "agy", "--", group, prior}, input: input, want: "Custom title [tg-cli-agy:waiting:" + sid + "]\n"},
		{name: "legacy", args: NormalizeStatuslineArgs([]string{"agy-title", "--", group, prior})[1:], input: input, want: "Custom title [tg-cli-agy:waiting:" + sid + "]\n"},
		{name: "idle with omitted mode", args: []string{"--backend", "agy", "--", group, ""}, input: `{"agent_state":"idle","conversation_id":"` + sid + `"}`, want: "Antigravity [tg-cli-agy-mode:default] [tg-cli-agy:idle:" + sid + "]\n"},
		{name: "invalid state and SID", args: []string{"--backend", "agy", "--", group, ""}, input: `{"agent_state":"bad state","conversation_id":"invalid"}`, want: "Antigravity [tg-cli-agy:unknown:]\n"},
		{name: "malformed JSON", args: []string{"--backend", "agy", "--", group, ""}, input: "{", errorContains: "unexpected end of JSON input"},
		{name: "oversize JSON", args: []string{"--backend", "agy", "--", group, ""}, input: `{"padding":"` + strings.Repeat("a", 1<<20) + `"}`, errorContains: "unexpected end of JSON input"},
		{name: "invalid hex", args: []string{"--backend", "agy", "--", group, "a"}, input: input, errorContains: "invalid AGY statusline"},
		{name: "invalid group", args: []string{"--backend", "agy", "--", "another-group", ""}, input: input, errorContains: "invalid AGY statusline"},
		{name: "missing argument", args: []string{"--backend", "agy", "--", group}, input: input, errorContains: "accepts 2 arg"},
		{name: "unknown backend", args: []string{"--backend", "unknown"}, errorContains: "unknown statusline backend"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			command := newStatuslineCommand()
			command.SilenceUsage = true
			command.SilenceErrors = true
			command.SetArgs(test.args)
			command.SetIn(strings.NewReader(test.input))
			command.SetOut(&output)
			err := command.Execute()
			if test.errorContains == "" && err != nil || test.errorContains != "" && (err == nil || !strings.Contains(err.Error(), test.errorContains)) {
				t.Fatalf("error = %v, want %q", err, test.errorContains)
			}
			if output.String() != test.want {
				t.Fatalf("stdout = %q, want %q", output.String(), test.want)
			}
		})
	}
	copied, err := os.ReadFile(payloadCopy)
	if err != nil || string(copied) != input {
		t.Fatalf("custom command stdin = %q, error = %v, want %q", copied, err, input)
	}
}

func TestNormalizeStatuslineArgs(t *testing.T) {
	const group = "tg-cli-0123456789abcdef"
	for _, original := range []string{"", "00ff"} {
		input := []string{"agy-title", "--", group, original}
		want := []string{"statusline", "--backend", "agy", "--", group, original}
		if got := NormalizeStatuslineArgs(input); !slices.Equal(got, want) {
			t.Errorf("NormalizeStatuslineArgs(%q) = %q, want %q", input, got, want)
		}
	}
	for _, input := range [][]string{
		nil,
		{"agy-title", "--", group, "", "extra"},
		{"agy-title", "--", group},
		{"agy-title", group, ""},
		{"agy-title", "--", "tg-cli-0123456789abcde", ""},
		{"agy-title", "--", group, "abc"},
		{"agy-title", "--", group, "zz"},
		{"agy-title", "--", group, "AA"},
		{"--config-dir", "/tmp/test", "agy-title", "--", group, ""},
		{"statusline", "--backend", "agy", "--", group, ""},
	} {
		if got := NormalizeStatuslineArgs(input); !slices.Equal(got, input) {
			t.Errorf("NormalizeStatuslineArgs(%q) unexpectedly changed args to %q", input, got)
		}
	}
}
