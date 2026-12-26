package matrix

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type RunnerOptions struct {
	OutputDir    string
	Target       string
	IncludeIDs   []string
	Execute      bool
	SettleDelay  time.Duration
	CaseTimeout  time.Duration
	StartGateway string
	StopGateway  string
	StartEbusd   string
	StopEbusd    string
	SmokeCommand string

	Transports       []string
	SessionID        string
	Candidate        string
	HardwareSetup    string
	ExternalClient   string
	MuxENHAddr       string
	EbusdCommandAddr string
	ExplorerCommand  string
	// WorkloadInitiator and WorkloadTarget are hex bytes: the initiator the
	// harness clients use and the target of their identification requests.
	WorkloadInitiator string
	WorkloadTarget    string
	LocalTarget       string
	// ConfirmAdapterAction is asked immediately before a W-class cell runs
	// its first command; without a confirmation the cell fails unexecuted.
	ConfirmAdapterAction func(caseID string, action string) bool
}

type commandResult struct {
	Name      string `json:"name"`
	Command   string `json:"command"`
	LogFile   string `json:"log_file"`
	Status    string `json:"status"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Error     string `json:"error,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
}

// CaseVerdict is the verdict of one cell. Every field of the matrix schema is
// written, empty or not; only error is omitted when there is none.
type CaseVerdict struct {
	CaseID              string          `json:"case_id"`
	Suite               string          `json:"suite"`
	Kind                TopologyKind    `json:"kind"`
	SouthboundTransport string          `json:"southbound_transport"`
	Invariant           string          `json:"invariant"`
	InvariantFamily     string          `json:"invariant_family"`
	Composition         string          `json:"composition"`
	NorthboundClient    string          `json:"northbound_client"`
	HardwareSetup       string          `json:"hardware_setup"`
	SessionID           string          `json:"session_id"`
	Candidate           string          `json:"candidate"`
	Target              string          `json:"target"`
	Status              string          `json:"status"`
	Outcome             string          `json:"outcome"`
	Expected            string          `json:"expected"`
	Expectation         string          `json:"expectation"`
	InfraReason         string          `json:"infra_reason"`
	PlannedReason       string          `json:"planned_reason"`
	Error               string          `json:"error,omitempty"`
	StartedAt           string          `json:"started_at"`
	EndedAt             string          `json:"ended_at"`
	ConfigFiles         []string        `json:"config_files"`
	LogFiles            []string        `json:"log_files"`
	Commands            []commandResult `json:"commands"`
}

type Runner struct {
	options RunnerOptions
	nowUTC  func() time.Time

	// Client workload plumbing.
	workload      workloadAddresses
	dial          func(ctx context.Context, address string) (net.Conn, error)
	metricsClient *http.Client
	metricsURL    string
	listen        func(network string, address string) (net.Listener, error)
}

const (
	actualStatusPlanned = "planned"
	actualStatusPassed  = "passed"
	actualStatusFailed  = "failed"

	expectedStatusPass = "pass"
	expectedStatusFail = "fail"

	caseOutcomePlanned = "planned"
	caseOutcomePass    = "pass"
	caseOutcomeFail    = "fail"
	caseOutcomeXFail   = "xfail"
	caseOutcomeXPass   = "xpass"
	caseOutcomeBlocked = "blocked-infra"

	infraReasonAdapterNoSignal = "adapter_no_signal"
	cleanupCommandTimeout      = 30 * time.Second
)

func NewRunner(options RunnerOptions) (*Runner, error) {
	if strings.TrimSpace(options.OutputDir) == "" {
		options.OutputDir = "results"
	}
	options.Target = strings.TrimSpace(strings.ToLower(options.Target))
	if options.Target == "" {
		options.Target = "local"
	}
	if options.Target != "local" && options.Target != "ha-addon" {
		return nil, fmt.Errorf("unsupported target %q (allowed: local, ha-addon)", options.Target)
	}
	if options.SettleDelay < 0 {
		return nil, fmt.Errorf("settle delay must be >= 0")
	}
	if options.CaseTimeout < 0 {
		return nil, fmt.Errorf("case timeout must be >= 0")
	}
	workload, err := validateAdapterMuxOptions(&options)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{}
	return &Runner{
		options: options,
		nowUTC: func() time.Time {
			return time.Now().UTC()
		},
		workload: workload,
		dial: func(ctx context.Context, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		},
		listen:        net.Listen,
		metricsClient: http.DefaultClient,
		metricsURL:    gatewayMetricsURL(),
	}, nil
}

// Run plans or executes the selected cells and rebuilds index.json.
func (runner *Runner) Run(ctx context.Context) ([]CaseVerdict, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return runner.runAdapterMuxV2(ctx)
}

func (runner *Runner) runPlannedCommand(
	ctx context.Context,
	logFilePath string,
	name string,
	command string,
	enabled bool,
	env []string,
) commandResult {
	result := commandResult{
		Name:    name,
		Command: strings.TrimSpace(command),
		LogFile: filepath.ToSlash(logFilePath),
		Status:  "skipped",
	}

	if !enabled {
		return result
	}
	if result.Command == "" {
		result.Status = "failed"
		result.Error = fmt.Sprintf("%s command is empty", name)
		return result
	}

	logFile, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		result.Status = "failed"
		result.Error = err.Error()
		return result
	}
	defer func() {
		_ = logFile.Close()
	}()

	start := runner.nowUTC()
	result.StartedAt = start.Format(time.RFC3339)
	_, _ = fmt.Fprintf(logFile, "\n[%s] %s\n", name, result.Command)

	cmd := exec.CommandContext(ctx, "/bin/sh", "-lc", result.Command)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	runErr := cmd.Run()

	end := runner.nowUTC()
	result.EndedAt = end.Format(time.RFC3339)
	if runErr == nil {
		result.Status = "passed"
		return result
	}

	result.Status = "failed"
	result.Error = runErr.Error()
	if exitErr, ok := runErr.(*exec.ExitError); ok {
		result.ExitCode = exitErr.ExitCode()
	}
	return result
}

func buildCaseEnv(
	testCase TopologyCase,
	target string,
	caseDir string,
	configDir string,
	logDir string,
) []string {
	return []string{
		"MATRIX_CASE_ID=" + testCase.ID,
		"MATRIX_SUITE=" + SuiteAdapterMuxV2,
		"MATRIX_CASE_KIND=" + string(testCase.Kind),
		"MATRIX_TARGET=" + target,
		"MATRIX_CASE_DIR=" + caseDir,
		"MATRIX_CONFIG_DIR=" + configDir,
		"MATRIX_LOG_DIR=" + logDir,
		"MATRIX_GATEWAY_TRANSPORT=" + string(testCase.GatewayTransport),
		"MATRIX_EBUSD_TRANSPORT=" + string(testCase.EbusdTransport),
		"MATRIX_USES_EBUSD=" + boolString(testCase.UsesEbusd),
	}
}

func boolString(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o644)
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	filtered := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		filtered = append(filtered, trimmed)
	}
	return filtered
}

func classifyCaseOutcome(actualStatus string, expectedStatus string, infraReason string) string {
	if actualStatus == actualStatusPlanned {
		return caseOutcomePlanned
	}
	if strings.TrimSpace(infraReason) != "" {
		return caseOutcomeBlocked
	}
	if expectedStatus == expectedStatusFail {
		if actualStatus == actualStatusFailed {
			return caseOutcomeXFail
		}
		if actualStatus == actualStatusPassed {
			return caseOutcomeXPass
		}
	}
	if actualStatus == actualStatusPassed {
		return caseOutcomePass
	}
	return caseOutcomeFail
}

func inferInfraReasonFromLog(logFilePath string) string {
	data, err := os.ReadFile(logFilePath)
	if err != nil {
		return ""
	}
	lower := strings.ToLower(string(data))
	if strings.Contains(lower, "adapter preflight failed: ebus signal is not acquired") ||
		strings.Contains(lower, "adapter preflight failed: ebus initial signal is not acquired") {
		return infraReasonAdapterNoSignal
	}
	if strings.Contains(lower, "adapter reports ebus signal: no signal") {
		return infraReasonAdapterNoSignal
	}
	if strings.Contains(lower, "ebus signal: no signal") {
		return infraReasonAdapterNoSignal
	}
	return ""
}
