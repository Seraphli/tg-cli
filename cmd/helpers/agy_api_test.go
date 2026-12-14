package helpers

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Seraphli/tg-cli/internal/config"
)

const agyAPIConversation = "8b526c4d-697b-4860-b943-e481d744d5ba"
const agyAPITrajectory = "43be712b-d4f4-40cc-93a0-319baa8e8a2b"
const agyAPIWaiting = `{
  "trajectory": {
    "trajectoryId": "43be712b-d4f4-40cc-93a0-319baa8e8a2b",
    "cascadeId": "8b526c4d-697b-4860-b943-e481d744d5ba",
    "steps": [{}, {}, {}, {}, {
      "type": "CORTEX_STEP_TYPE_GENERIC",
      "status": "CORTEX_STEP_STATUS_WAITING",
      "metadata": {
        "toolCall": {"id": "call_native", "name": "run_command", "argumentsJson": "{}"},
        "sourceTrajectoryStepInfo": {"trajectoryId": "43be712b-d4f4-40cc-93a0-319baa8e8a2b", "stepIndex": 4, "cascadeId": "8b526c4d-697b-4860-b943-e481d744d5ba"}
      },
      "requestedInteraction": {
        "permission": {
          "resource": {"action": "unsandboxed", "target": "touch /tmp/native.marker"},
          "actionDescription": "Create native marker file",
          "persistSuggestionType": "PERSIST_SUGGESTION_TYPE_SUGGESTED",
          "suggestedPersistPattern": "touch",
          "triggerSource": {"type": "TYPE_DEFAULT_GRANT", "detail": "unsandboxed(*)"},
          "shellName": "bash"
        }
      }
    }]
  },
  "status": "CASCADE_RUN_STATUS_RUNNING",
  "numTotalSteps": 5
}`

func agyAPIStep() AGYNativeStep {
	return AGYNativeStep{
		TrajectoryID: agyAPITrajectory, Index: 4, ToolID: "call_native", Status: "CORTEX_STEP_STATUS_WAITING",
		Permission: &AGYNativePermission{Action: "unsandboxed", Target: "touch /tmp/native.marker", Description: "Create native marker file"},
	}
}

func agyAPITestClient(t *testing.T, handler http.HandlerFunc) *AGYClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := "application/json"
		if strings.HasSuffix(r.URL.Path, "/StreamAgentStateUpdates") {
			content = "application/connect+json"
		}
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != content || r.Header.Get("x-codeium-csrf-token") != "test-native-credential" {
			t.Error("native request did not carry the expected method and headers")
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	logPath := filepath.Join(t.TempDir(), "native.log")
	log := "I1203 server.go:2854] Starting language server process with pid 4321\n" +
		"I1203 server.go:1360] Language server listening on random port at 45431 for HTTPS (gRPC)\n" +
		"I1203 server.go:1368] Language server listening on random port at " + strings.TrimPrefix(server.URL, "http://127.0.0.1:") + " for HTTP\n"
	if err := os.WriteFile(logPath, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	env := []byte("ANTIGRAVITY_SERVER_CSRF_TOKEN=test-native-credential\x00TG_CLI_AGY_LOG_FILE=" + logPath + "\x00")
	client, err := openAGYClient("4321", env, func() string { return "4321" })
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestAGYWatchStepSinglePage(t *testing.T) {
	var calls, extra atomic.Int32
	client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var q struct {
			ConversationID         string
			InitialStepsPageBounds struct{ StartIndex, EndIndexExclusive int }
		}
		var header [5]byte
		if _, err := io.ReadFull(r.Body, header[:]); err != nil || !strings.HasSuffix(r.URL.Path, "/StreamAgentStateUpdates") ||
			json.NewDecoder(io.LimitReader(r.Body, int64(binary.BigEndian.Uint32(header[1:])))).Decode(&q) != nil ||
			q.ConversationID != agyAPIConversation {
			t.Error("invalid step subscription")
			return
		}
		bounds := q.InitialStepsPageBounds
		w.Header().Set("Content-Type", "application/connect+json")
		send := func(page string) {
			data := fmt.Sprintf(`{"update":{"conversationId":%q,"trajectoryId":%q,"mainTrajectoryUpdate":{"stepsUpdate":%s}}}`, q.ConversationID, agyAPITrajectory, page)
			frame := binary.BigEndian.AppendUint32([]byte{0}, uint32(len(data)))
			if _, err := w.Write(append(frame, data...)); err != nil {
				t.Error(err)
			}
			w.(http.Flusher).Flush()
		}
		if bounds.StartIndex != 4 || (bounds.EndIndexExclusive != 0 && bounds.EndIndexExclusive <= 4) {
			t.Error("unexpected history range")
			return
		}
		step := func(status, fields string) {
			send(fmt.Sprintf(`{"indices":[4],"steps":[{"status":"CORTEX_STEP_STATUS_%s","metadata":{"toolCall":{"id":"call_native"}}%s}]}`, status, fields))
		}
		step("RUNNING", "")
		if bounds.EndIndexExclusive == 0 || bounds.EndIndexExclusive > 5 {
			output := strings.Repeat("x", 64<<10)
			send(fmt.Sprintf(`{"indices":[5],"steps":[{"runCommand":{"output":%q}}],"totalLength":6}`, output))
			extra.Add(int32(len(output)))
		} else {
			send(`{"totalLength":6}`)
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(3200 * time.Millisecond):
		}
		step("WAITING", `,"requestedInteraction":{"permission":{"resource":{"action":"command","target":"echo ok"}}}`)
		step("RUNNING", fmt.Sprintf(`,"completedInteractions":[{"request":{"permission":{"resource":{"action":"command","target":"echo ok"}}},"response":{"trajectoryId":%q,"stepIndex":4,"permission":{"allow":true}}}]`, agyAPITrajectory))
		step("DONE", "")
		<-r.Context().Done()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	var got []AGYNativeStep
	err := client.WatchStep(ctx, agyAPIConversation, 4, func(s AGYNativeStep) error {
		got = append(got, s)
		if s.Status == "CORTEX_STEP_STATUS_DONE" {
			return io.EOF
		}
		return nil
	})
	if err != io.EOF || calls.Load() != 1 || extra.Load() != 0 || len(got) != 4 ||
		got[0].Status != "CORTEX_STEP_STATUS_RUNNING" || got[1].Status != "CORTEX_STEP_STATUS_WAITING" ||
		got[1].Index != 4 || got[1].TrajectoryID != agyAPITrajectory || got[1].ToolID != "call_native" ||
		got[1].Permission == nil || got[1].Permission.Target != "echo ok" ||
		got[2].Status != "CORTEX_STEP_STATUS_RUNNING" || len(got[2].CompletedPermissions) != 1 || !got[2].CompletedPermissions[0].Allow ||
		got[3].Status != "CORTEX_STEP_STATUS_DONE" {
		t.Fatalf("calls=%d unrelated bytes=%d steps=%+v err=%v", calls.Load(), extra.Load(), got, err)
	}
}

func TestAGYAPIStepReadsNativePermission(t *testing.T) {
	client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/exa.language_server_pb.LanguageServerService/GetCascadeTrajectory" {
			t.Errorf("unexpected method: %s", r.URL.Path)
		}
		var request map[string]string
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !reflect.DeepEqual(request, map[string]string{"cascadeId": agyAPIConversation}) {
			t.Errorf("unexpected request: %v err=%v", request, err)
		}
		fmt.Fprint(w, agyAPIWaiting)
	})
	step, err := client.Step(agyAPIConversation, 4)
	if err != nil || !reflect.DeepEqual(step, agyAPIStep()) || client.PID != "4321" {
		t.Fatalf("step=%+v err=%v", step, err)
	}
}

func TestAGYAPIStepLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		wantErr        error
	}{
		{"not created", `{}`, ErrAGYStepUnavailable},
		{"different conversation", strings.ReplaceAll(agyAPIWaiting, agyAPIConversation, "00000000-0000-0000-0000-000000000000"), ErrAGYApprovalExpired},
		{"completed without tool metadata", `{"trajectory":{"trajectoryId":"` + agyAPITrajectory + `","cascadeId":"` + agyAPIConversation + `","steps":[{},{},{},{},{"status":"CORTEX_STEP_STATUS_DONE"}]}}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.response) })
			step, err := client.Step(agyAPIConversation, 4)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("step=%+v err=%v want=%v", step, err, tc.wantErr)
			}
			if tc.wantErr == nil && (step.Status != "CORTEX_STEP_STATUS_DONE" || step.ToolID != "" || step.Permission != nil) {
				t.Fatalf("completed native step was not preserved: %+v", step)
			}
		})
	}
}

func TestAGYAPIDecideUsesSinglePermission(t *testing.T) {
	for _, allow := range []bool{true, false} {
		t.Run(fmt.Sprint(allow), func(t *testing.T) {
			methods := make(chan string, 2)
			client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
				method := strings.TrimPrefix(r.URL.Path, "/exa.language_server_pb.LanguageServerService/")
				methods <- method
				if method == "GetCascadeTrajectory" {
					fmt.Fprint(w, agyAPIWaiting)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				want := map[string]any{
					"cascadeId": agyAPIConversation,
					"interaction": map[string]any{"trajectoryId": agyAPITrajectory, "stepIndex": float64(4),
						"permission": map[string]any{"allow": allow, "scope": "PERMISSION_SCOPE_ONCE"}},
				}
				if !reflect.DeepEqual(body, want) {
					t.Errorf("unexpected decision: %#v", body)
				}
				fmt.Fprint(w, `{}`)
			})
			if err := client.Decide(agyAPIConversation, agyAPIStep(), allow); err != nil {
				t.Fatal(err)
			}
			if len(methods) != 2 {
				t.Fatalf("decision used %d native calls", len(methods))
			}
			if got := []string{<-methods, <-methods}; !reflect.DeepEqual(got, []string{"GetCascadeTrajectory", "HandleCascadeUserInteraction"}) {
				t.Fatalf("decision did not recheck the native step: %q", got)
			}
		})
	}
}

func TestAGYAPIDecideRejectsChangedIdentity(t *testing.T) {
	for _, tc := range []struct{ name, before, after string }{
		{"trajectory", agyAPITrajectory, "different-trajectory"},
		{"tool", "call_native", "call_new"},
		{"completed", "CORTEX_STEP_STATUS_WAITING", "CORTEX_STEP_STATUS_DONE"},
		{"permission absent", `"permission":`, `"otherInteraction":`},
		{"action", `"action": "unsandboxed"`, `"action": "command"`},
		{"target", "touch /tmp/native.marker", "touch /tmp/different.marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
					t.Errorf("stale decision was submitted: %s", r.URL.Path)
				}
				fmt.Fprint(w, strings.ReplaceAll(agyAPIWaiting, tc.before, tc.after))
			})
			if err := client.Decide(agyAPIConversation, agyAPIStep(), true); !errors.Is(err, ErrAGYApprovalExpired) {
				t.Fatalf("changed native request was accepted: %v", err)
			}
		})
	}
}

func TestAGYAPICancelAndProcessChange(t *testing.T) {
	var calls atomic.Int32
	client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !strings.HasSuffix(r.URL.Path, "/CancelCascadeInvocation") {
			t.Errorf("unexpected method: %s", r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, map[string]string{"cascadeId": agyAPIConversation}) {
			t.Errorf("unexpected cancellation: %v err=%v", body, err)
		}
		fmt.Fprint(w, `{}`)
	})
	if err := client.Cancel(agyAPIConversation); err != nil {
		t.Fatal(err)
	}
	client.processID = func() string { return "new-process" }
	if err := client.Cancel(agyAPIConversation); !errors.Is(err, ErrAGYApprovalExpired) {
		t.Fatalf("replaced process was accepted: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("request was sent to a replaced process")
	}
}

func TestAGYAPIDecideRechecksProcessAfterRead(t *testing.T) {
	var changed atomic.Bool
	client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/GetCascadeTrajectory") {
			t.Errorf("decision reached a replaced process: %s", r.URL.Path)
		}
		changed.Store(true)
		fmt.Fprint(w, agyAPIWaiting)
	})
	client.processID = func() string {
		if changed.Load() {
			return "new-process"
		}
		return "4321"
	}
	if err := client.Decide(agyAPIConversation, agyAPIStep(), true); !errors.Is(err, ErrAGYApprovalExpired) {
		t.Fatalf("decision accepted after process changed: %v", err)
	}
}

func TestAGYAPIConnectionErrorsHideCredentials(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "/unexpected-redirect")
				w.WriteHeader(status)
				fmt.Fprint(w, "test-native-credential")
			})
			err := client.Cancel(agyAPIConversation)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || strings.Contains(err.Error(), "test-native-credential") {
				t.Fatalf("unsafe or missing connection error: %v", err)
			}
		})
	}
	_, err := openAGYClient("4321", []byte("UNRELATED=value\x00"), func() string { return "4321" })
	if !errors.Is(err, ErrAGYNoConnection) {
		t.Fatalf("missing typed no-connection error: %v", err)
	}
}

func TestAGYAPILogRequiresMatchingProcess(t *testing.T) {
	for _, tc := range []struct {
		name, log string
		port      int
	}{
		{"matching HTTP", "Starting language server process with pid 42\nLanguage server listening on random port at 40000 for HTTPS (gRPC)\nLanguage server listening on random port at 40001 for HTTP\n", 40001},
		{"old process first", "Starting language server process with pid 41\nLanguage server listening on random port at 40000 for HTTP\nStarting language server process with pid 42\nLanguage server listening on random port at 40001 for HTTP\n", 40001},
		{"another process", "Starting language server process with pid 41\nLanguage server listening on random port at 40000 for HTTP\n", 0},
		{"port before process", "Language server listening on random port at 40000 for HTTP\nStarting language server process with pid 42\n", 0},
		{"HTTPS only", "Starting language server process with pid 42\nLanguage server listening on random port at 40000 for HTTPS (gRPC)\n", 0},
		{"invalid port", "Starting language server process with pid 42\nLanguage server listening on random port at 65536 for HTTP\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port, err := agyHTTPPort(strings.NewReader(tc.log), "42")
			if port != tc.port || (err != nil) != (tc.port == 0) {
				t.Fatalf("port=%d err=%v", port, err)
			}
		})
	}
}

func TestAGYDirectLaunch(t *testing.T) {
	for _, command := range []string{
		"agy", " '/path with spaces/agy' --model \"$MODEL\"", "agy 'a;b' a\\|b",
		"./agy --log-file \"$LOG_PATH\"", "~/bin/agy", "agy '$(literal)'",
	} {
		if !IsDirectAGYLaunch(command) {
			t.Errorf("did not recognize %q", command)
		}
	}
	for _, command := range []string{
		"cat", "env COMMAND=1 agy", "agy ; cat", "agy | cat", "agy && cat",
		"agy &", "agy > log", "agy $(other)", "agy `other`", "agy # comment",
		"agy 'unterminated", "agy ./x\ncat",
		"$BIN/agy", "agy{,x}", "agy \\",
	} {
		if IsDirectAGYLaunch(command) {
			t.Errorf("classified an ambiguous command as Antigravity: %q", command)
		}
	}
}

func TestAGYLaunchScriptPreservesShellArguments(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, "config's root")
	workDir := filepath.Join(dir, "pane workdir")
	binDir := filepath.Join(dir, "pane executable")
	for _, path := range []string{configDir, workDir, binDir} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	executable := filepath.Join(binDir, "agy")
	if err := os.WriteFile(executable, []byte(`#!/bin/sh
printf '%s\n' "$TG_CLI_AGY_LOG_FILE" "${#ANTIGRAVITY_SERVER_CSRF_TOKEN}" "$@"
`), 0700); err != nil {
		t.Fatal(err)
	}
	previous := config.ConfigDir
	config.ConfigDir = configDir
	t.Cleanup(func() { config.ConfigDir = previous })

	logDir := filepath.Join(configDir, "agy")
	launchDir := filepath.Join(logDir, "launch")
	native := `agy --model "$MODEL" --effort high --sandbox`
	for _, tc := range []struct {
		name, command, log string
		extra              []string
	}{
		{"default", native, "", nil},
		{"relative log", native + ` --log-file "$RELATIVE_LOG"`, filepath.Join(workDir, "relative log.txt"), []string{"--log-file", "relative log.txt"}},
		{"absolute log", quoteAGYShell(executable) + ` --model "$MODEL" --effort high --sandbox --log-file="$ABSOLUTE_LOG"`, filepath.Join(dir, "user absolute.log"), []string{"--log-file=" + filepath.Join(dir, "user absolute.log")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.log != "" {
				if err := os.WriteFile(tc.log, []byte("existing log"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			initialLogs, err := filepath.Glob(filepath.Join(logDir, "native-*.log"))
			if err != nil {
				t.Fatal(err)
			}
			command, cleanup, err := PrepareAGYLaunch(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			info, err := os.Stat(launchDir)
			if err != nil || info.Mode().Perm() != 0700 {
				t.Fatalf("launch directory is not private: %v %v", info, err)
			}
			files, err := os.ReadDir(launchDir)
			if err != nil || len(files) != 1 {
				t.Fatalf("launch files: %v %v", files, err)
			}
			path := filepath.Join(launchDir, files[0].Name())
			info, err = os.Stat(path)
			if err != nil || info.Mode().Perm() != 0600 || !info.Mode().IsRegular() {
				t.Fatalf("launch file is not private: %v %v", info, err)
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			_, key, _ := strings.Cut(string(body), "ANTIGRAVITY_SERVER_CSRF_TOKEN=")
			secret, _, _ := strings.Cut(key, " ")
			if len(secret) != 64 || strings.Contains(command, secret) || !strings.HasSuffix(command, " "+tc.command) {
				t.Fatal("launch command leaked credentials or changed the native command")
			}
			run := exec.Command("/bin/sh", "-c", command)
			run.Dir = workDir
			run.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "MODEL=DeepSeek Flash",
				"RELATIVE_LOG=relative log.txt", "ABSOLUTE_LOG="+tc.log)
			output, err := run.CombinedOutput()
			if err != nil {
				t.Fatalf("launch failed: %v", err)
			}
			got := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
			if len(got) < 2 || got[1] != "64" || strings.Contains(string(output), secret) {
				t.Fatal("missing or exposed Antigravity credential")
			}
			log := got[0]
			want := []string{"--model", "DeepSeek Flash", "--effort", "high", "--sandbox"}
			if tc.log == "" {
				want = append([]string{"--log-file", log}, want...)
				info, err := os.Stat(log)
				if err != nil || filepath.Dir(log) != logDir || info.Mode().Perm() != 0600 {
					t.Fatalf("invalid native log: %v %v", info, err)
				}
			} else {
				want = append(want, tc.extra...)
				currentLogs, _ := filepath.Glob(filepath.Join(logDir, "native-*.log"))
				content, err := os.ReadFile(tc.log)
				if log != tc.log || !reflect.DeepEqual(initialLogs, currentLogs) || err != nil || string(content) != "existing log" {
					t.Fatal("explicit log was changed or a default log was created")
				}
			}
			if !reflect.DeepEqual(got[2:], want) {
				t.Fatalf("argv=%q want=%q", got[2:], want)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("consumed launch file remains")
			}
		})
	}
}

func TestAGYLaunchScriptFailureCleanup(t *testing.T) {
	previous := config.ConfigDir
	config.ConfigDir = t.TempDir()
	t.Cleanup(func() { config.ConfigDir = previous })
	dir := filepath.Join(config.ConfigDir, "agy", "launch")
	assertEmpty := func() {
		t.Helper()
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 0 {
			t.Fatalf("unused scripts remain: %v %v", files, err)
		}
		logs, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "native-*.log"))
		if err != nil || len(logs) != 0 {
			t.Fatalf("unused default logs remain: %v %v", logs, err)
		}
	}
	missing := quoteAGYShell(filepath.Join(t.TempDir(), "agy"))
	command, cleanup, err := PrepareAGYLaunch(missing)
	if err != nil {
		t.Fatal(err)
	}
	cleanup()
	assertEmpty()
	if err := exec.Command("/bin/sh", "-c", command).Run(); err == nil {
		t.Fatal("unused script could run after cleanup")
	}

	command, cleanup, err = PrepareAGYLaunch(missing)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := exec.Command("/bin/sh", "-c", command).Run(); err == nil {
		t.Fatal("missing Antigravity executable succeeded")
	}
	assertEmpty()

	broken := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(broken, []byte("#!/not/an/executable\n"), 0700); err != nil {
		t.Fatal(err)
	}
	command, cleanup, err = PrepareAGYLaunch(quoteAGYShell(broken))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if err := exec.Command("/bin/sh", "-c", command).Run(); err == nil {
		t.Fatal("Antigravity with a broken interpreter succeeded")
	}
	assertEmpty()

	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := PrepareAGYLaunch("agy"); err == nil {
		t.Fatal("accepted an existing public launch directory")
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("existing directory permissions were changed: %v %v", info, err)
	}
}

func TestAGYLaunchLeavesAdjacentPaneEnvironmentUntouched(t *testing.T) {
	dir := t.TempDir()
	previous := config.ConfigDir
	config.ConfigDir = dir
	t.Cleanup(func() { config.ConfigDir = previous })
	t.Setenv("ANTIGRAVITY_SERVER_CSRF_TOKEN", "")
	t.Setenv("TG_CLI_AGY_LOG_FILE", "")

	agy := filepath.Join(dir, "agy-bin", "agy")
	if err := os.Mkdir(filepath.Dir(agy), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agy, []byte(`#!/bin/sh
test -n "$ANTIGRAVITY_SERVER_CSRF_TOKEN" && test -f "$TG_CLI_AGY_LOG_FILE"
`), 0700); err != nil {
		t.Fatal(err)
	}
	command, cleanup, err := PrepareAGYLaunch(quoteAGYShell(agy))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	socket := filepath.Join(dir, "tmux.sock")
	tmux := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("tmux", append([]string{"-S", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("isolated tmux %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	pane := tmux("-f", "/dev/null", "new-session", "-d", "-P", "-F", "#{pane_id}", "-s", "launch", "sh")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	adjacent := tmux("split-window", "-d", "-t", pane, "-P", "-F", "#{pane_id}", "sh")
	shellPID := tmux("display-message", "-pt", pane, "#{pane_pid}")
	launchReceipt := filepath.Join(dir, "launched")
	for _, run := range []struct{ pane, command string }{
		{pane, command + " && touch " + quoteAGYShell(launchReceipt)},
		{adjacent, `test -z "$ANTIGRAVITY_SERVER_CSRF_TOKEN$TG_CLI_AGY_LOG_FILE" && touch ` + quoteAGYShell(filepath.Join(dir, "plain"))},
		{pane, `test -z "$ANTIGRAVITY_SERVER_CSRF_TOKEN$TG_CLI_AGY_LOG_FILE" && touch ` + quoteAGYShell(filepath.Join(dir, "original"))},
	} {
		tmux("send-keys", "-t", run.pane, "-l", run.command)
		tmux("send-keys", "-t", run.pane, "Enter")
	}
	deadline := time.Now().Add(3 * time.Second)
	for _, receipt := range []string{launchReceipt, filepath.Join(dir, "plain"), filepath.Join(dir, "original")} {
		for {
			if _, err := os.Stat(receipt); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing launch or shell environment receipt: %s", filepath.Base(receipt))
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if tmux("display-message", "-pt", pane, "#{pane_pid}") != shellPID {
		t.Fatal("Antigravity launch replaced the original shell")
	}
}

func TestAGYRestartArgumentsPreserveMode(t *testing.T) {
	args := []string{"agy", "--sandbox=true", "--dangerously-skip-permissions", "--model=DeepSeek Flash", "--effort", "high", "--conversation", "old", "--log-file", "old.log"}
	want := " --sandbox=true --dangerously-skip-permissions --model 'DeepSeek Flash' --effort 'high'"
	if got := agyRestartArguments(args); got != want {
		t.Fatalf("restart arguments=%q want=%q", got, want)
	}
	if got := agyRestartArguments([]string{"agy", "--sandbox=false", "--dangerously-skip-permissions=false"}); got != " --sandbox=false" {
		t.Fatalf("disabled flags became enabled: %q", got)
	}
}

func TestAGYAPIStepReadsCompletedPermissionIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, trajectory, index, permission string
		want                                []AGYCompletedPermission
	}{
		{"explicit allow", agyAPITrajectory, `,"stepIndex":4`, `{"allow":true}`, []AGYCompletedPermission{{Resource: AGYPermissionResource{Action: "unsandboxed", Target: "touch /tmp/native.marker"}, Allow: true}}},
		{"explicit deny", agyAPITrajectory, `,"stepIndex":4`, `{"allow":false}`, []AGYCompletedPermission{{Resource: AGYPermissionResource{Action: "unsandboxed", Target: "touch /tmp/native.marker"}, Allow: false}}},
		{"absent allow", agyAPITrajectory, `,"stepIndex":4`, `{}`, nil},
		{"other trajectory", agyAPIConversation, `,"stepIndex":4`, `{"allow":true}`, nil},
		{"other step", agyAPITrajectory, `,"stepIndex":3`, `{"allow":true}`, nil},
		{"absent step", agyAPITrajectory, "", `{"allow":false}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"trajectory":{"trajectoryId":%q,"cascadeId":%q,"steps":[{},{},{},{},{
				"status":"CORTEX_STEP_STATUS_CANCELED",
				"metadata":{"toolCall":{"id":"call_native"}},
				"completedInteractions":[{
					"request":{"permission":{"resource":{"action":"unsandboxed","target":"touch /tmp/native.marker"}}},
					"response":{"trajectoryId":%q%s,"permission":%s}
				}]
			}]}}`, agyAPITrajectory, agyAPIConversation, tc.trajectory, tc.index, tc.permission)
			client := agyAPITestClient(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
			step, err := client.Step(agyAPIConversation, 4)
			if err != nil || !reflect.DeepEqual(step.CompletedPermissions, tc.want) {
				t.Fatalf("completed permissions = %+v, err=%v, want %+v", step.CompletedPermissions, err, tc.want)
			}
		})
	}
}
