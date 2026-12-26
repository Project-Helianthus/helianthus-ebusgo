//go:build !tinygo

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type dryRunVerdict struct {
	CaseID              string `json:"case_id"`
	Kind                string `json:"kind"`
	SouthboundTransport string `json:"southbound_transport"`
	Invariant           string `json:"invariant"`
	InvariantFamily     string `json:"invariant_family"`
	Composition         string `json:"composition"`
	Status              string `json:"status"`
	Outcome             string `json:"outcome"`
	InfraReason         string `json:"infra_reason"`
	PlannedReason       string `json:"planned_reason"`
	Expected            string `json:"expected"`
	Expectation         string `json:"expectation"`
}

func readJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// testdata/dryrun-cells.tsv is the recorded dry run of the matrix, one line per
// cell in index order: case ID, kind, southbound transport, invariant, family,
// composition, reserved category, status, outcome, reason, expected result and
// expectation, with "-" for an empty value.
func TestDryRunWritesTheRecordedCells(t *testing.T) {
	t.Parallel()

	outputDir := filepath.Join(t.TempDir(), "results")
	var stdout, stderr bytes.Buffer
	if status := run([]string{"--output-dir", outputDir}, strings.NewReader(""), &stdout, &stderr); status != 0 {
		t.Fatalf("exit status %d: %s", status, stderr.String())
	}
	if want := "matrix complete: suite=adaptermux-v2 total=173 "; !strings.HasPrefix(stdout.String(), want) {
		t.Fatalf("summary = %q; want the prefix %q", stdout.String(), want)
	}

	var index struct {
		Cases []dryRunVerdict `json:"cases"`
	}
	readJSON(t, filepath.Join(outputDir, "index.json"), &index)

	data, err := os.ReadFile(filepath.Join("testdata", "dryrun-cells.tsv"))
	if err != nil {
		t.Fatalf("read recorded cells: %v", err)
	}
	want := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(want) != 173 || len(index.Cases) != len(want) {
		t.Fatalf("index holds %d cells, the record %d; want 173", len(index.Cases), len(want))
	}

	for position, verdict := range index.Cases {
		var config struct {
			Cell struct {
				Reserved *struct {
					ID string `json:"id"`
				} `json:"reserved"`
			} `json:"cell"`
		}
		readJSON(t, filepath.Join(outputDir, verdict.CaseID, "configs", "workload.json"), &config)
		category := ""
		if config.Cell.Reserved != nil {
			category = config.Cell.Reserved.ID
		}
		values := []string{
			verdict.CaseID, verdict.Kind, verdict.SouthboundTransport, verdict.Invariant,
			verdict.InvariantFamily, verdict.Composition, category, verdict.Status, verdict.Outcome,
			verdict.InfraReason + verdict.PlannedReason, verdict.Expected, verdict.Expectation,
		}
		for field := range values {
			if values[field] == "" {
				values[field] = "-"
			}
		}
		if got := strings.Join(values, "\t"); got != want[position] {
			t.Errorf("cell %d differs:\n got %q\nwant %q", position, got, want[position])
		}
	}
}

// The option set is exact: an option added to or removed from the command
// shows here.
func TestCommandOptions(t *testing.T) {
	t.Parallel()

	_, flags, err := parseOptions(nil, io.Discard)
	if err != nil {
		t.Fatalf("parseOptions error = %v", err)
	}
	var got []string
	flags.VisitAll(func(f *flag.Flag) { got = append(got, f.Name) })
	want := []string{
		"candidate", "case-timeout", "cases", "ebusd-command-addr", "execute", "external-client",
		"hardware-setup", "local-target-addr", "mux-enh-addr", "output-dir", "session-id", "settle-delay", "smoke-command",
		"start-ebusd", "start-gateway", "stop-ebusd", "stop-gateway", "target", "transports",
		"vrc-explorer-command", "workload-initiator-addr", "workload-target-addr",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("options = %v; want %v", got, want)
	}
}

func TestParseOptionsFillsEveryRunnerOption(t *testing.T) {
	t.Parallel()

	_, flags, err := parseOptions(nil, io.Discard)
	if err != nil {
		t.Fatalf("parseOptions error = %v", err)
	}
	// Every option gets a value of its own, so a swapped binding shows.
	var args []string
	flags.VisitAll(func(f *flag.Flag) {
		value := "value-of-" + f.Name
		switch f.Name {
		case "execute":
			value = "true"
		case "settle-delay":
			value = "7s"
		case "case-timeout":
			value = "11s"
		}
		args = append(args, "--"+f.Name+"="+value)
	})
	options, _, err := parseOptions(args, io.Discard)
	if err != nil {
		t.Fatalf("parseOptions error = %v", err)
	}
	got := reflect.ValueOf(options)
	want := map[string]string{
		"OutputDir": "value-of-output-dir", "Target": "value-of-target", "IncludeIDs": "[value-of-cases]",
		"Execute": "true", "SettleDelay": "7s", "CaseTimeout": "11s",
		"StartGateway": "value-of-start-gateway", "StopGateway": "value-of-stop-gateway",
		"StartEbusd": "value-of-start-ebusd", "StopEbusd": "value-of-stop-ebusd",
		"SmokeCommand": "value-of-smoke-command", "Transports": "[value-of-transports]",
		"SessionID": "value-of-session-id", "Candidate": "value-of-candidate",
		"HardwareSetup": "value-of-hardware-setup", "ExternalClient": "value-of-external-client",
		"MuxENHAddr": "value-of-mux-enh-addr", "EbusdCommandAddr": "value-of-ebusd-command-addr",
		"ExplorerCommand": "value-of-vrc-explorer-command", "LocalTarget": "value-of-local-target-addr",
		"WorkloadInitiator": "value-of-workload-initiator-addr", "WorkloadTarget": "value-of-workload-target-addr",
	}
	for index := 0; index < got.NumField(); index++ {
		name := got.Type().Field(index).Name
		if name == "ConfirmAdapterAction" {
			continue
		}
		if value := fmt.Sprint(got.Field(index).Interface()); value != want[name] {
			t.Errorf("%s = %q; want %q", name, value, want[name])
		}
	}
}

func TestRunExitStatus(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"help", []string{"--help"}, 0},
		{"unknown option", []string{"--no-such-option"}, 2},
		{"transports without a target", []string{"--output-dir", t.TempDir(), "--transports", "ENS",
			"--session-id", "session-a", "--candidate", "candidate-a", "--hardware-setup", "setup-a"}, 1},
		{"unknown case", []string{"--output-dir", t.TempDir(), "--cases", "ENS-AD11"}, 1},
	} {
		if got := run(tc.args, strings.NewReader(""), io.Discard, io.Discard); got != tc.want {
			t.Errorf("%s: exit status %d; want %d", tc.name, got, tc.want)
		}
	}
}

func TestRequireExplicitTarget(t *testing.T) {
	t.Parallel()

	if err := requireExplicitTarget([]string{"ENS"}, false); err == nil {
		t.Fatalf("--transports without --target must be rejected")
	}
	if err := requireExplicitTarget([]string{"ENS"}, true); err != nil {
		t.Fatalf("explicit target rejected: %v", err)
	}
	if err := requireExplicitTarget(nil, false); err != nil {
		t.Fatalf("an unfiltered dry run needs no explicit target: %v", err)
	}
}

func TestPromptAdapterActionRequiresTypedCaseID(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	confirm := promptAdapterAction(strings.NewReader("UDP-DS01\nyes\n"), &out)
	if !confirm("UDP-DS01", "switch the adapter protocol") {
		t.Fatalf("typed case ID not accepted")
	}
	if confirm("TCP-DS01", "switch the adapter protocol") {
		t.Fatalf("a different answer was accepted")
	}
	if confirm("TCP-DS01", "switch the adapter protocol") {
		t.Fatalf("end of input was accepted")
	}
	if !strings.Contains(out.String(), "Type UDP-DS01 to confirm") {
		t.Fatalf("prompt = %q", out.String())
	}
}
