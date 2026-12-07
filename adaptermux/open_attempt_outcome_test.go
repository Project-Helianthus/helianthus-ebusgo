package adaptermux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestRejectedSettingsFailBeforeAnyDial(t *testing.T) {
	badPhantom := "0xZZ"
	for _, tc := range []struct {
		name    string
		change  func(*AdapterDirectSettings)
		mode    string
		message string
	}{
		{"empty address", func(s *AdapterDirectSettings) { s.Address = "" }, "", "adapter-direct requires an address"},
		{"idle", func(s *AdapterDirectSettings) { s.Timing.IdleReleaseGrace = 0 }, "", "adapter mux timing durations must be positive"},
		{"ownership", func(s *AdapterDirectSettings) { s.Timing.MaxOwnershipDuration = 0 }, "", "adapter mux timing durations must be positive"},
		{"read", func(s *AdapterDirectSettings) { s.Timing.ReadTimeout = 0 }, "", "adapter mux timing durations must be positive"},
		{"phantom list", func(s *AdapterDirectSettings) { s.PhantomInitiatorRejectBytes = &badPhantom }, "", `invalid -phantom-initiator-reject-bytes "0xZZ": invalid hex byte "0xZZ"`},
		{"classifier", func(*AdapterDirectSettings) {}, "invalid", "expected off|shadow|enforce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(v8classifier.EnvVarName, tc.mode)
			settings := AdapterDirectSettings{
				Protocol: "adapter-direct", Network: "tcp4", Address: "127.0.0.1:19001",
				Timing: &AdapterMuxTiming{200 * time.Millisecond, 10 * time.Second, 50 * time.Millisecond},
			}
			tc.change(&settings)
			var dials atomic.Int32
			ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
				ConnectStart: func(string, string) { dials.Add(1) },
			})
			active, mux, closeFn, err := OpenAdapterDirect(ctx, &settings)
			if closeFn != nil {
				_ = closeFn()
			}
			var local *AdapterDirectConfigError
			if active != nil || mux != nil || closeFn != nil || !errors.As(err, &local) ||
				engine.OpenFailureClass(err) != "config_rejected" || !strings.Contains(err.Error(), tc.message) ||
				dials.Load() != 0 || engine.HandshakeText(err) != "" {
				t.Fatalf("open = (%T, %p, %t, %v), class = %q, dials = %d, handshake = %q",
					active, mux, closeFn != nil, err, engine.OpenFailureClass(err), dials.Load(), engine.HandshakeText(err))
			}
		})
	}
}

func TestHandshakeTraceRecordsInitAttempts(t *testing.T) {
	failure := fmt.Errorf("adaptermux: INIT handshake failed: %w", ebuserrors.ErrInvalidPayload)
	featureLine := func(attempt int, features byte) string {
		return fmt.Sprintf("adaptermux: INIT attempt %d: features=0x%02X (want 0x01), retrying", attempt, features)
	}
	failedLine := func(attempt int, cause error) string {
		return fmt.Sprintf("adaptermux: INIT attempt %d failed: %v (retrying)", attempt, cause)
	}
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"unconfirmed then invalid", []string{featureLine(1, 0), featureLine(2, 0), featureLine(3, 0),
			failedLine(4, ebuserrors.ErrInvalidPayload), failedLine(5, ebuserrors.ErrInvalidPayload)},
			"init_attempts=5, features_seen=0x00/0x00/0x00, payload_class=invalid_payload/invalid_payload"},
		{"attempt count", []string{failedLine(1, ebuserrors.ErrInvalidPayload), failedLine(2, ebuserrors.ErrInvalidPayload)},
			"init_attempts=2, features_seen=none, payload_class=invalid_payload/invalid_payload"},
		{"features and order", []string{featureLine(1, 0x02), featureLine(2, 0x80), featureLine(3, 0), failedLine(4, ebuserrors.ErrTimeout)},
			"init_attempts=4, features_seen=0x02/0x80/0x00, payload_class=timeout"},
		{"payload classes", []string{
			failedLine(1, fmt.Errorf("enh init ebus error 0x01: %w", ebuserrors.ErrInvalidPayload)),
			failedLine(2, fmt.Errorf("enh transport read closed: %w", ebuserrors.ErrTransportClosed)),
			failedLine(3, fmt.Errorf("enh init host error 0x02: %w", ebuserrors.ErrAdapterHostError)),
			failedLine(4, ebuserrors.ErrAdapterReset),
			failedLine(5, errors.New("unexpected")),
		}, "init_attempts=5, features_seen=none, payload_class=invalid_payload/transport_closed/adapter_host_error/adapter_reset/failed"},
		{"features only", []string{featureLine(1, 0)}, "init_attempts=1, features_seen=0x00, payload_class=none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, reference bytes.Buffer
			// Compare the prefixes and source locations produced by the
			// same call site with and without tracing.
			trace := &handshakeTrace{}
			traced := trace.logger(log.New(&out, "process ", log.Lshortfile|log.Lmsgprefix))
			plain := log.New(&reference, "process ", log.Lshortfile|log.Lmsgprefix)
			for _, logger := range []*log.Logger{traced, plain} {
				logger.Print("adaptermux: dialing")
				for _, line := range tc.lines {
					logger.Print(line)
				}
			}
			got := trace.finish(failure)
			var handshake *engine.HandshakeFailure
			if !errors.As(got, &handshake) || got.Error() != failure.Error() || !errors.Is(got, failure) ||
				engine.OpenFailureClass(got) != "invalid_payload" {
				t.Fatalf("finish = %v; want original failure with a handshake", got)
			}
			if text := engine.HandshakeText(got); text != ", handshake=("+tc.want+")" {
				t.Fatalf("handshake = %q; want outcome %q", text, tc.want)
			}
			for _, logger := range []*log.Logger{traced, plain} {
				logger.Print(failedLine(9, ebuserrors.ErrInvalidPayload))
			}
			if out.String() != reference.String() || trace.outcome.String() != tc.want {
				t.Fatalf("logs = %q, want %q; final outcome = %q, want %q", &out, &reference, trace.outcome, tc.want)
			}
		})
	}

	trace := &handshakeTrace{}
	trace.logger(log.New(io.Discard, "", 0)).Print("adaptermux: dial tcp: connection refused")
	if got := trace.finish(failure); got != failure {
		t.Fatalf("failure before INIT = %v; want original error", got)
	}
	success := &handshakeTrace{}
	success.observe(featureLine(1, 0))
	if got := success.finish(nil); got != nil {
		t.Fatalf("successful open = %v; want nil", got)
	}
}

func TestOpenKeepsMultiplexerInitLinesInTheProcessLog(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	served := make(chan error, 1)
	go func() {
		served <- serveFailedAdapterInit(listener)
	}()

	var out bytes.Buffer
	originalWriter, originalFlags, originalPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(&out)
	log.SetFlags(0)
	log.SetPrefix("process ")
	t.Cleanup(func() {
		log.SetOutput(originalWriter)
		log.SetFlags(originalFlags)
		log.SetPrefix(originalPrefix)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	settings := AdapterDirectSettings{Protocol: "adapter-direct", Network: "tcp4", Address: listener.Addr().String()}
	active, mux, closeFn, err := OpenAdapterDirect(ctx, &settings)
	if closeFn != nil {
		_ = closeFn()
	}
	if active != nil || mux != nil || closeFn != nil || !errors.Is(err, ebuserrors.ErrInvalidPayload) ||
		engine.OpenFailureClass(err) != "invalid_payload" {
		t.Fatalf("open = (%T, %p, %t, %v), class = %q; want post-dial INIT failure", active, mux, closeFn != nil, err, engine.OpenFailureClass(err))
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	const wantOutcome = ", handshake=(init_attempts=5, features_seen=0x00/0x00/0x00, payload_class=invalid_payload/invalid_payload)"
	if got := engine.HandshakeText(err); got != wantOutcome {
		t.Fatalf("handshake = %q; want %q", got, wantOutcome)
	}
	var want strings.Builder
	for attempt := 1; attempt <= 3; attempt++ {
		fmt.Fprintf(&want, "process adaptermux: INIT attempt %d: features=0x00 (want 0x01), retrying\n", attempt)
	}
	for attempt := 4; attempt <= 5; attempt++ {
		fmt.Fprintf(&want, "process adaptermux: INIT attempt %d failed: enh init ebus error 0x01: %v (retrying)\n", attempt, ebuserrors.ErrInvalidPayload)
	}
	if got := out.String(); got != want.String() {
		t.Fatalf("process log = %q; want %q", got, want.String())
	}
}

func serveFailedAdapterInit(listener net.Listener) error {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		return err
	}
	for attempt := 1; attempt <= 5; attempt++ {
		var got [2]byte
		if _, err := io.ReadFull(conn, got[:]); err != nil {
			return err
		}
		if want := transport.EncodeENH(transport.ENHReqInit, 1); got != want {
			return fmt.Errorf("INIT %d = %x; want %x", attempt, got, want)
		}
		reply := transport.EncodeENH(transport.ENHResResetted, 0)
		if attempt >= 4 {
			reply = transport.EncodeENH(transport.ENHResErrorEBUS, 1)
		}
		if _, err := conn.Write(reply[:]); err != nil {
			return err
		}
	}
	return nil
}
