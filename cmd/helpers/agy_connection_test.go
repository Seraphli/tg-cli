package helpers

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAGYConnectionDistinguishesMissingProcessAndBinding(t *testing.T) {
	for _, pid := range []string{"", "0"} {
		_, err := readAGYProcessEnvironment(pid)
		if !errors.Is(err, ErrAGYApprovalExpired) || errors.Is(err, ErrAGYNoConnection) {
			t.Fatalf("process %q returned %v, want expired", pid, err)
		}
	}

	const secret = "test-native-secret"
	logPath := filepath.Join(t.TempDir(), "absent-native.log")
	tokenEntry := "ANTIGRAVITY_SERVER_CSRF_TOKEN=" + secret + "\x00"
	logEntry := "TG_CLI_AGY_LOG_FILE=" + logPath + "\x00"
	for _, env := range []string{"", tokenEntry, logEntry} {
		_, err := openAGYClient("4321", []byte(env), func() string { return "4321" })
		if !errors.Is(err, ErrAGYNoConnection) || errors.Is(err, ErrAGYApprovalExpired) || strings.Contains(err.Error(), secret) {
			t.Fatalf("incomplete binding returned %v, want no connection", err)
		}
	}
	_, err := openAGYClient("4321", []byte(tokenEntry+logEntry), func() string { return "4321" })
	if !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrAGYApprovalExpired) || errors.Is(err, ErrAGYNoConnection) || strings.Contains(err.Error(), secret) {
		t.Fatalf("missing native log returned %v, want ordinary log read error", err)
	}
}

func TestAGYStepRejectsResponseFromReplacedProcess(t *testing.T) {
	var replaced atomic.Bool
	client := agyAPITestClient(t, func(w http.ResponseWriter, r *http.Request) {
		replaced.Store(true)
		fmt.Fprint(w, agyAPIWaiting)
	})
	client.processID = func() string {
		if replaced.Load() {
			return "5678"
		}
		return "4321"
	}
	step, err := client.Step(agyAPIConversation, 4)
	if !errors.Is(err, ErrAGYApprovalExpired) || step.Permission != nil {
		t.Fatalf("step=%+v err=%v, want expired without a permission", step, err)
	}
}
