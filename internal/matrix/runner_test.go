package matrix

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// runOneCell executes ENH-AD01, a cell with no external client, with the given
// smoke command.
func runOneCell(t *testing.T, mutate func(*RunnerOptions)) CaseVerdict {
	t.Helper()
	options := RunnerOptions{
		OutputDir:     filepath.Join(t.TempDir(), "results"),
		Target:        "local",
		IncludeIDs:    []string{"ENH-AD01"},
		Execute:       true,
		SessionID:     "session-a",
		Candidate:     "candidate-a",
		HardwareSetup: "setup-enh",
		StartGateway:  "echo gateway-start",
		StopGateway:   "echo gateway-stop",
		SmokeCommand:  "echo smoke-ok",
	}
	mutate(&options)
	runner, err := NewRunner(options)
	if err != nil {
		t.Fatalf("NewRunner error = %v", err)
	}
	verdicts, err := runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if len(verdicts) != 1 {
		t.Fatalf("len(verdicts) = %d; want 1", len(verdicts))
	}
	return verdicts[0]
}

func commandOf(t *testing.T, verdict CaseVerdict, name string) commandResult {
	t.Helper()
	for _, command := range verdict.Commands {
		if command.Name == name {
			return command
		}
	}
	t.Fatalf("%s command result missing from %+v", name, verdict.Commands)
	return commandResult{}
}

func TestRunnerExecuteCapturesFailure(t *testing.T) {
	t.Parallel()

	verdict := runOneCell(t, func(options *RunnerOptions) { options.SmokeCommand = "exit 7" })
	if verdict.Status != actualStatusFailed || verdict.Outcome != caseOutcomeFail || verdict.InfraReason != "" || verdict.Error == "" {
		t.Fatalf("verdict = %+v", verdict)
	}
	smoke := commandOf(t, verdict, "smoke")
	if smoke.Status != actualStatusFailed || smoke.ExitCode != 7 {
		t.Fatalf("smoke = %+v; want failed with exit 7", smoke)
	}
}

func TestRunnerExecuteClassifiesBlockedInfra(t *testing.T) {
	t.Parallel()

	verdict := runOneCell(t, func(options *RunnerOptions) {
		options.StartGateway = "printf 'adapter preflight failed: eBUS initial signal is not acquired\\n'; exit 1"
	})
	if verdict.Status != actualStatusFailed || verdict.Outcome != caseOutcomeBlocked || verdict.InfraReason != infraReasonAdapterNoSignal {
		t.Fatalf("verdict = %+v", verdict)
	}
}

func TestRunnerRunsCleanupAfterCaseTimeout(t *testing.T) {
	t.Parallel()

	verdict := runOneCell(t, func(options *RunnerOptions) {
		options.CaseTimeout = 100 * time.Millisecond
		options.SmokeCommand = "sleep 2"
	})
	if verdict.Status != actualStatusFailed {
		t.Fatalf("verdict status = %q; want failed", verdict.Status)
	}
	if stop := commandOf(t, verdict, "gateway-stop"); stop.Status != actualStatusPassed {
		t.Fatalf("gateway-stop = %+v; want passed", stop)
	}
}

func TestClassifyCaseOutcome(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		actual, expected, infra, want string
	}{
		{actualStatusPlanned, expectedStatusPass, "", caseOutcomePlanned},
		{actualStatusPlanned, expectedStatusFail, "", caseOutcomePlanned},
		{actualStatusPassed, expectedStatusPass, "", caseOutcomePass},
		{actualStatusFailed, expectedStatusPass, "", caseOutcomeFail},
		{actualStatusFailed, expectedStatusFail, "", caseOutcomeXFail},
		{actualStatusPassed, expectedStatusFail, "", caseOutcomeXPass},
		{actualStatusFailed, expectedStatusFail, infraReasonAdapterNoSignal, caseOutcomeBlocked},
	} {
		if got := classifyCaseOutcome(tc.actual, tc.expected, tc.infra); got != tc.want {
			t.Errorf("classifyCaseOutcome(%q, %q, %q) = %q; want %q", tc.actual, tc.expected, tc.infra, got, tc.want)
		}
	}
}
