//go:build !tinygo

// Command matrix-runner plans and runs the adaptermux-v2 transport conformance
// matrix. Without --execute it is a dry run that executes nothing.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/internal/matrix"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// parseOptions reads the command line into runner options. flags is returned so
// that the caller and the tests can see which options exist and were set.
func parseOptions(args []string, stderr io.Writer) (matrix.RunnerOptions, *flag.FlagSet, error) {
	flags := flag.NewFlagSet("matrix-runner", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var options matrix.RunnerOptions
	flags.StringVar(&options.OutputDir, "output-dir", "results", "matrix output directory")
	flags.StringVar(&options.Target, "target", "local", "execution target: local|ha-addon")
	includeIDs := flags.String("cases", "", "comma-separated case IDs (default: all cases)")
	flags.BoolVar(&options.Execute, "execute", false, "execute commands instead of dry-run planning")
	flags.DurationVar(&options.SettleDelay, "settle-delay", 3*time.Second, "delay after service startup")
	flags.DurationVar(&options.CaseTimeout, "case-timeout", 2*time.Minute, "per-case timeout (0 disables timeout)")
	flags.StringVar(&options.StartGateway, "start-gateway", "", "shell command to start gateway service")
	flags.StringVar(&options.StopGateway, "stop-gateway", "", "shell command to stop gateway service")
	flags.StringVar(&options.StartEbusd, "start-ebusd", "", "shell command to start ebusd service")
	flags.StringVar(&options.StopEbusd, "stop-ebusd", "", "shell command to stop ebusd service")
	flags.StringVar(&options.SmokeCommand, "smoke-command", "", "shell command that executes smoke validation")
	transports := flags.String("transports", "", "comma-separated axis-1 transports of one hardware setup (ENS,ENH,UDP,TCP,UARTENS,UARTENH,UARTRAW)")
	flags.StringVar(&options.SessionID, "session-id", "", "opaque session label shared by every invocation of one session")
	flags.StringVar(&options.Candidate, "candidate", "", "opaque candidate label shared by every invocation of one session")
	flags.StringVar(&options.HardwareSetup, "hardware-setup", "", "opaque label of the hardware setup that runs the selected transports")
	flags.StringVar(&options.ExternalClient, "external-client", "", "CX01 external client: ebusd|vrc-explorer (default ebusd)")
	flags.StringVar(&options.MuxENHAddr, "mux-enh-addr", "", "host:port of the mux ENH listener for the synthetic contender")
	flags.StringVar(&options.EbusdCommandAddr, "ebusd-command-addr", "", "host:port of the ebusd command port for the guarded ebusd workload and relay")
	flags.StringVar(&options.ExplorerCommand, "vrc-explorer-command", "", "VRC Explorer executable run as a guarded read-only scan for CX01")
	flags.StringVar(&options.WorkloadInitiator, "workload-initiator-addr", "", "initiator address (hex) of the harness clients")
	flags.StringVar(&options.WorkloadTarget, "workload-target-addr", "", "target address (hex) of the identification workload")
	flags.StringVar(&options.LocalTarget, "local-target-addr", "", "unused responder-only address (hex) for the synthetic target in PX09–PX11")
	if err := flags.Parse(args); err != nil {
		return options, flags, err
	}
	options.IncludeIDs = splitCSV(*includeIDs)
	options.Transports = splitCSV(*transports)
	return options, flags, nil
}

// run is the command; it returns the exit status.
func run(args []string, stdin io.Reader, stdout io.Writer, stderr io.Writer) int {
	options, flags, err := parseOptions(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		return 2
	}
	logger := log.New(stderr, "", log.LstdFlags)

	targetSet := false
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "target" {
			targetSet = true
		}
	})
	if err := requireExplicitTarget(options.Transports, targetSet); err != nil {
		logger.Printf("matrix runner options: %v", err)
		return 1
	}
	options.ConfirmAdapterAction = promptAdapterAction(stdin, stderr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runner, err := matrix.NewRunner(options)
	if err != nil {
		logger.Printf("matrix runner options: %v", err)
		return 1
	}

	verdicts, err := runner.Run(ctx)
	if err != nil {
		logger.Printf("matrix run failed after %d case(s): %v", len(verdicts), err)
		return 1
	}

	passed, failed, planned, xfailed, xpassed, blocked := 0, 0, 0, 0, 0, 0
	for _, verdict := range verdicts {
		switch verdict.Outcome {
		case "pass":
			passed++
		case "xfail":
			xfailed++
		case "xpass":
			xpassed++
		case "blocked-infra":
			blocked++
		case "fail":
			failed++
		default:
			planned++
		}
	}

	_, _ = fmt.Fprintf(
		stdout,
		"matrix complete: suite=%s total=%d pass=%d fail=%d xfail=%d xpass=%d blocked=%d planned=%d output=%s\n",
		matrix.SuiteAdapterMuxV2,
		len(verdicts),
		passed,
		failed,
		xfailed,
		xpassed,
		blocked,
		planned,
		options.OutputDir,
	)
	return 0
}

// requireExplicitTarget enforces that a filtered invocation names its target
// instead of inheriting the default.
func requireExplicitTarget(transports []string, targetSet bool) error {
	if len(transports) > 0 && !targetSet {
		return fmt.Errorf("--target is required with --transports")
	}
	return nil
}

// promptAdapterAction asks the operator, at action time, to confirm a W-class
// cell by typing its case ID.
func promptAdapterAction(in io.Reader, out io.Writer) func(caseID string, action string) bool {
	reader := bufio.NewReader(in)
	return func(caseID string, action string) bool {
		_, _ = fmt.Fprintf(out, "%s\nType %s to confirm the adapter-side action now, anything else to skip: ", action, caseID)
		line, err := reader.ReadString('\n')
		if err != nil && line == "" {
			return false
		}
		return strings.TrimSpace(line) == caseID
	}
}

func splitCSV(value string) []string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, ",")
	filtered := make([]string, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}
