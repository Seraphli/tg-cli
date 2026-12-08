package helpers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Seraphli/tg-cli/internal/injector"
)

var (
	ErrAGYStepUnavailable = errors.New("Antigravity tool step is not available yet")
	ErrAGYApprovalExpired = errors.New("Antigravity approval has expired")
	ErrAGYNoConnection    = errors.New("Antigravity native connection is not enabled")
	agyLogProcess         = regexp.MustCompile(`Starting language server process with pid ([0-9]+)(?:\s|$)`)
	agyLogHTTP            = regexp.MustCompile(`Language server listening on random port at ([0-9]+) for HTTP(?:\s|$)`)
)

type AGYClient struct {
	PID       string
	address   string
	token     string
	http      *http.Client
	processID func() string
}

type AGYNativeStep struct {
	TrajectoryID         string
	Index                int
	ToolID               string
	Status               string
	Permission           *AGYNativePermission
	CompletedPermissions []AGYCompletedPermission
}

type AGYPermissionResource struct {
	Action string `json:"action"`
	Target string `json:"target"`
}

type AGYCompletedPermission struct {
	Resource AGYPermissionResource
	Allow    bool
}

type AGYNativePermission struct {
	Action      string
	Target      string
	Description string
}

func OpenAGYClient(target injector.TmuxTarget) (*AGYClient, string, error) {
	processID := func() string { return AGYProcessID(target) }
	pid := processID()
	env, err := readAGYProcessEnvironment(pid)
	if err != nil {
		return nil, pid, err
	}
	client, err := openAGYClient(pid, env, processID)
	return client, pid, err
}

func readAGYProcessEnvironment(pid string) ([]byte, error) {
	if pid == "" {
		return nil, fmt.Errorf("%w: the native process is no longer running", ErrAGYApprovalExpired)
	}
	env, err := os.ReadFile(filepath.Join("/proc", pid, "environ"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: the native process disappeared while reading its environment", ErrAGYApprovalExpired)
	}
	if err != nil {
		return nil, fmt.Errorf("read Antigravity process environment: %w", err)
	}
	return env, nil
}

func openAGYClient(pid string, env []byte, processID func() string) (*AGYClient, error) {
	var token, logPath string
	for _, entry := range bytes.Split(env, []byte{0}) {
		key, value, _ := strings.Cut(string(entry), "=")
		switch key {
		case "ANTIGRAVITY_SERVER_CSRF_TOKEN":
			token = value
		case "TG_CLI_AGY_LOG_FILE":
			logPath = value
		}
	}
	if token == "" || logPath == "" {
		return nil, ErrAGYNoConnection
	}
	if !filepath.IsAbs(logPath) {
		return nil, fmt.Errorf("Antigravity native log path is not absolute")
	}
	log, err := os.Open(logPath)
	if err != nil {
		return nil, fmt.Errorf("open Antigravity native log: %w", err)
	}
	defer log.Close()
	port, err := agyHTTPPort(log, pid)
	if err != nil {
		return nil, err
	}
	client := &AGYClient{
		PID:       pid,
		address:   "http://127.0.0.1:" + strconv.Itoa(port),
		token:     token,
		processID: processID,
		http: &http.Client{
			Timeout: 3 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	if err := client.checkProcess(); err != nil {
		return nil, err
	}
	return client, nil
}

func agyHTTPPort(log io.Reader, pid string) (int, error) {
	scanner := bufio.NewScanner(log)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	var logPID string
	for scanner.Scan() {
		line := scanner.Text()
		if match := agyLogProcess.FindStringSubmatch(line); len(match) > 0 {
			logPID = match[1]
		}
		if logPID != pid {
			continue
		}
		if match := agyLogHTTP.FindStringSubmatch(line); len(match) > 0 {
			port, err := strconv.Atoi(match[1])
			if err != nil || port < 1 || port > 65535 {
				return 0, fmt.Errorf("Antigravity native log contains an invalid HTTP port")
			}
			return port, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("read Antigravity native log: %w", err)
	}
	return 0, fmt.Errorf("Antigravity native HTTP port is not available for the current process")
}

func (c *AGYClient) checkProcess() error {
	if c.PID == "" || c.processID() != c.PID {
		return fmt.Errorf("%w: the native process changed", ErrAGYApprovalExpired)
	}
	return nil
}

func (c *AGYClient) call(method string, request, response any) error {
	return c.callContext(context.Background(), method, request, response)
}

func (c *AGYClient) callContext(ctx context.Context, method string, request, response any) error {
	if err := c.checkProcess(); err != nil {
		return err
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.address+"/exa.language_server_pb.LanguageServerService/"+method, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-codeium-csrf-token", c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Antigravity %s request failed: %w", method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Antigravity %s returned HTTP %d", method, resp.StatusCode)
	}
	if response != nil {
		if err := json.NewDecoder(resp.Body).Decode(response); err != nil {
			return fmt.Errorf("decode Antigravity %s response: %w", method, err)
		}
	}
	return nil
}

// ContextUsage reads the current turn's latest model estimate from the native API.
func (c *AGYClient) ContextUsage(sessionID string, anchorStep int) (ContextUsage, error) {
	if !ValidAGYID(sessionID) || anchorStep < 0 {
		return ContextUsage{}, fmt.Errorf("invalid Antigravity context query identity")
	}
	var response struct {
		Trajectory struct {
			CascadeID string `json:"cascadeId"`
			Generator []struct {
				Steps []int `json:"stepIndices"`
				Chat  *struct {
					Start struct {
						Window struct {
							Used *int `json:"estimatedTokensUsed"`
							Size int  `json:"maxContextTokens"`
						} `json:"contextWindowMetadata"`
					} `json:"chatStartMetadata"`
				} `json:"chatModel"`
			} `json:"generatorMetadata"`
		} `json:"trajectory"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.callContext(ctx, "GetCascadeTrajectory", map[string]string{"cascadeId": sessionID}, &response); err != nil {
		return ContextUsage{}, err
	}
	if err := c.checkProcess(); err != nil {
		return ContextUsage{}, err
	}
	if response.Trajectory.CascadeID != sessionID {
		return ContextUsage{}, fmt.Errorf("Antigravity native conversation changed")
	}
	for _, generator := range slices.Backward(response.Trajectory.Generator) {
		if generator.Chat == nil || !slices.ContainsFunc(generator.Steps, func(step int) bool { return step > anchorStep }) {
			continue
		}
		window := generator.Chat.Start.Window
		if window.Size > 0 && window.Used != nil && *window.Used >= 0 {
			return ContextUsage{
				Percent:    100 * float64(*window.Used) / float64(window.Size),
				UsedTokens: *window.Used,
				WindowSize: window.Size,
			}, nil
		}
		break
	}
	return ContextUsage{}, fmt.Errorf("Antigravity native context window is unavailable for this turn")
}

func (c *AGYClient) Step(sessionID string, index int) (AGYNativeStep, error) {
	var step AGYNativeStep
	if !ValidAGYID(sessionID) || index < 0 {
		return step, fmt.Errorf("invalid Antigravity tool step identity")
	}
	var response struct {
		Trajectory struct {
			TrajectoryID string `json:"trajectoryId"`
			CascadeID    string `json:"cascadeId"`
			Steps        []struct {
				Status   string `json:"status"`
				Metadata struct {
					ToolCall struct {
						ID string `json:"id"`
					} `json:"toolCall"`
				} `json:"metadata"`
				RequestedInteraction struct {
					Permission *struct {
						Resource          AGYPermissionResource `json:"resource"`
						ActionDescription string                `json:"actionDescription"`
					} `json:"permission"`
				} `json:"requestedInteraction"`
				CompletedInteractions []struct {
					Request struct {
						Permission *struct {
							Resource AGYPermissionResource `json:"resource"`
						} `json:"permission"`
					} `json:"request"`
					Response struct {
						TrajectoryID string `json:"trajectoryId"`
						StepIndex    *int   `json:"stepIndex"`
						Permission   *struct {
							Allow *bool `json:"allow"`
						} `json:"permission"`
					} `json:"response"`
				} `json:"completedInteractions"`
			} `json:"steps"`
		} `json:"trajectory"`
	}
	if err := c.call("GetCascadeTrajectory", map[string]string{"cascadeId": sessionID}, &response); err != nil {
		return step, err
	}
	if err := c.checkProcess(); err != nil {
		return step, err
	}
	trajectory := response.Trajectory
	if trajectory.CascadeID != "" && trajectory.CascadeID != sessionID {
		return step, fmt.Errorf("%w: the native conversation changed", ErrAGYApprovalExpired)
	}
	if index >= len(trajectory.Steps) {
		return step, ErrAGYStepUnavailable
	}
	if trajectory.CascadeID == "" || trajectory.TrajectoryID == "" {
		return step, fmt.Errorf("Antigravity response is missing the native trajectory identity")
	}
	native := trajectory.Steps[index]
	step = AGYNativeStep{
		TrajectoryID: trajectory.TrajectoryID,
		Index:        index,
		ToolID:       native.Metadata.ToolCall.ID,
		Status:       native.Status,
	}
	if permission := native.RequestedInteraction.Permission; permission != nil {
		step.Permission = &AGYNativePermission{
			Action:      permission.Resource.Action,
			Target:      permission.Resource.Target,
			Description: permission.ActionDescription,
		}
	}
	for _, interaction := range native.CompletedInteractions {
		request, response := interaction.Request, interaction.Response
		if request.Permission == nil || response.Permission == nil || response.Permission.Allow == nil ||
			response.TrajectoryID != step.TrajectoryID || response.StepIndex == nil || *response.StepIndex != index {
			continue
		}
		step.CompletedPermissions = append(step.CompletedPermissions, AGYCompletedPermission{
			Resource: request.Permission.Resource,
			Allow:    *response.Permission.Allow,
		})
	}
	return step, nil
}

func (c *AGYClient) Decide(sessionID string, original AGYNativeStep, allow bool) error {
	if original.TrajectoryID == "" || original.ToolID == "" || original.Permission == nil || original.Permission.Action == "" || original.Status != "CORTEX_STEP_STATUS_WAITING" {
		return ErrAGYApprovalExpired
	}
	current, err := c.Step(sessionID, original.Index)
	if errors.Is(err, ErrAGYStepUnavailable) {
		return ErrAGYApprovalExpired
	}
	if err != nil {
		return err
	}
	if current.TrajectoryID != original.TrajectoryID || current.Index != original.Index || current.ToolID != original.ToolID ||
		current.Status != "CORTEX_STEP_STATUS_WAITING" || current.Permission == nil ||
		current.Permission.Action != original.Permission.Action || current.Permission.Target != original.Permission.Target {
		return ErrAGYApprovalExpired
	}
	return c.call("HandleCascadeUserInteraction", map[string]any{
		"cascadeId": sessionID,
		"interaction": map[string]any{
			"trajectoryId": original.TrajectoryID,
			"stepIndex":    original.Index,
			"permission":   map[string]any{"allow": allow, "scope": "PERMISSION_SCOPE_ONCE"},
		},
	}, nil)
}

func (c *AGYClient) Cancel(sessionID string) error {
	if !ValidAGYID(sessionID) {
		return fmt.Errorf("invalid Antigravity conversation identity")
	}
	return c.call("CancelCascadeInvocation", map[string]string{"cascadeId": sessionID}, nil)
}
