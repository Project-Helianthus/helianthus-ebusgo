package engine_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestOpenFailureClassIsClosed(t *testing.T) {
	refused := &net.OpError{
		Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 9999},
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
	}
	listen := &net.OpError{Op: "listen", Net: "tcp", Err: errors.New("in use")}
	dialTimeout := &net.OpError{Op: "dial", Net: "tcp", Err: openFailureTimeout{}}
	dialOther := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("other")}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"dial refused", fmt.Errorf("adaptermux: initial connect: dial tcp/%s: %w", refused.Addr, refused), "dial_refused"},
		{"dial unreachable host", &net.OpError{Op: "dial", Net: "tcp", Err: &net.OpError{Op: "connect", Err: syscall.EHOSTUNREACH}}, "dial_unreachable"},
		{"dial unreachable network", &net.OpError{Op: "dial", Net: "tcp", Err: &net.OpError{Op: "connect", Err: syscall.ENETUNREACH}}, "dial_unreachable"},
		{"dial other", dialOther, "dial_failed"},
		{"dial timeout", dialTimeout, "dial_timeout"},
		{"handshake timeout", fmt.Errorf("adaptermux: INIT handshake failed: %w", ebuserrors.ErrTimeout), "handshake_timeout"},
		{"transport closed", fmt.Errorf("enh transport read closed: %w", ebuserrors.ErrTransportClosed), "transport_closed"},
		{"adapter reset", fmt.Errorf("adaptermux: INIT: %w", ebuserrors.ErrAdapterReset), "start_failed"},
		{"deadline exceeded", fmt.Errorf("attempt: %w", context.DeadlineExceeded), "canceled"},
		{"canceled", fmt.Errorf("attempt: %w", context.Canceled), "canceled"},
		{"invalid payload", fmt.Errorf("x: %w", ebuserrors.ErrInvalidPayload), "invalid_payload"},
		{"listen", listen, "proxy_listen_failed"},
		{"runtime unavailable", transport.ErrDriverUnavailable, "runtime_unavailable"},
		{"config rejected", engine.RejectConfig(fmt.Errorf("x: %w", ebuserrors.ErrInvalidPayload)), "config_rejected"},
		{"quarantined", transport.ErrDriverSafetyQuarantined, "close_unconfirmed"},
		{"drain timeout", transport.ErrDriverStopTimeout, "drain_timeout"},
		{"other", errors.New("boom at adapter.invalid:9999"), "start_failed"},
		{"unclassified", errors.New("boom"), "start_failed"},
		{"nil", nil, "none"},
		{"rejection before cancellation", errors.Join(context.Canceled, engine.RejectConfig(ebuserrors.ErrInvalidPayload)), "config_rejected"},
		{"deadline before dial timeout", &net.OpError{Op: "dial", Err: context.DeadlineExceeded}, "canceled"},
		{"cancellation before quarantine", errors.Join(transport.ErrDriverSafetyQuarantined, context.Canceled), "canceled"},
		{"quarantine before drain timeout", errors.Join(transport.ErrDriverStopTimeout, transport.ErrDriverSafetyQuarantined), "close_unconfirmed"},
		{"drain timeout before listen", errors.Join(listen, transport.ErrDriverStopTimeout), "drain_timeout"},
		{"first network operation is listen", errors.Join(listen, refused), "proxy_listen_failed"},
		{"first network operation is dial", errors.Join(refused, listen), "dial_refused"},
		{"refused before unreachable", errors.Join(refused, syscall.EHOSTUNREACH), "dial_refused"},
		{"unreachable before dial timeout", errors.Join(dialTimeout, syscall.ENETUNREACH), "dial_unreachable"},
		{"dial before handshake timeout", errors.Join(ebuserrors.ErrTimeout, dialOther), "dial_failed"},
		{"handshake timeout before invalid payload", errors.Join(ebuserrors.ErrInvalidPayload, ebuserrors.ErrTimeout), "handshake_timeout"},
		{"invalid payload before transport closed", errors.Join(ebuserrors.ErrTransportClosed, ebuserrors.ErrInvalidPayload), "invalid_payload"},
		{"transport closed before unavailable", errors.Join(transport.ErrDriverUnavailable, ebuserrors.ErrTransportClosed), "transport_closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := engine.OpenFailureClass(tc.err); got != tc.want {
				t.Errorf("OpenFailureClass() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenFailureCauseNamesNoEndpoint(t *testing.T) {
	t.Run("TCP address without a port", func(t *testing.T) {
		_, _, err := engine.OpenTransport(context.Background(), engine.Config{
			TransportConfig: engine.TransportConfig{Network: "tcp", Address: "adapter.invalid"},
		})
		var addrErr *net.AddrError
		if !errors.As(err, &addrErr) {
			t.Fatalf("OpenTransport() error = %v, want a wrapped *net.AddrError", err)
		}
		const want = "missing port in address"
		if got := engine.OpenFailureCause(err); got != want {
			t.Errorf("OpenFailureCause() = %q, want %q", got, want)
		}
	})

	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 9999}
	refused := &net.OpError{
		Op: "dial", Net: "tcp", Addr: addr,
		Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refused dial", fmt.Errorf("adaptermux: initial connect: dial tcp/%s: %w", addr, refused), "connect: connection refused"},
		{"unknown host", fmt.Errorf("dial tcp/adapter.invalid:9999: %w", &net.OpError{
			Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "adapter.invalid"},
		}), "lookup: no such host"},
		{"dial timeout", &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: openFailureTimeout{}}, "i/o timeout"},
		{"rejected handshake", fmt.Errorf("adaptermux: INIT handshake failed after 5 attempts: enh init ebus error 0x01: %w", ebuserrors.ErrInvalidPayload), ebuserrors.ErrInvalidPayload.Error()},
		{"rejected endpoint", fmt.Errorf("invalid transport endpoint: %w: %w", ebuserrors.ErrInvalidPayload, fmt.Errorf("parse %q", "enh://192.0.2.10:9999")), ebuserrors.ErrInvalidPayload.Error()},
		{"identity mismatch", errors.New("ebus control: hub source generation not live"), "ebus control: hub source generation not live"},
		{"address-like text", errors.New("boom at adapter.invalid:9999 via enh://user@192.0.2.10:3333 and [2001:db8::1]:80 or 192.0.2.11"),
			"boom at <redacted> via <redacted> and <redacted> or <redacted>"},
		{"standalone user and host", errors.New("connection for user@adapter.invalid denied"), "connection for <redacted> denied"},
		{"multi-line text", errors.New("first line\nsecond line"), "first line second line"},
		{"mixed whitespace", errors.New(" \tfirst\r\n second\u2003line \t"), "first second line"},
		{"640 bytes", errors.New(strings.Repeat("x", 640)), strings.Repeat("x", 160)},
		{"nil", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := engine.OpenFailureCause(tc.err)
			if got != tc.want {
				t.Errorf("OpenFailureCause() = %q, want %q", got, tc.want)
			}
			if strings.ContainsAny(got, "\n\r") || len(got) > 160 {
				t.Errorf("cause is not one line of at most 160 bytes: %q", got)
			}
		})
	}
}

func TestRejectedConfigPreservesValidationError(t *testing.T) {
	if got := engine.RejectConfig(nil); got != nil {
		t.Fatalf("RejectConfig(nil) = %v, want nil", got)
	}
	validation := fmt.Errorf("invalid transport config: %w", ebuserrors.ErrInvalidPayload)
	if engine.IsRejectedConfig(nil) || engine.IsRejectedConfig(validation) {
		t.Fatal("an unmarked error was classified as a configuration rejection")
	}
	rejected := engine.RejectConfig(validation)
	if rejected.Error() != validation.Error() || errors.Unwrap(rejected) != validation {
		t.Fatalf("RejectConfig() changed the validation error: %v", rejected)
	}
	wrapped := fmt.Errorf("attempt: %w", rejected)
	var marker *engine.RejectedConfig
	if !engine.IsRejectedConfig(wrapped) || !errors.As(wrapped, &marker) || !errors.Is(wrapped, ebuserrors.ErrInvalidPayload) {
		t.Fatalf("wrapped rejection lost its marker or validation sentinel: %v", wrapped)
	}
}

type openFailureTimeout struct{}

func (openFailureTimeout) Error() string   { return "i/o timeout" }
func (openFailureTimeout) Timeout() bool   { return true }
func (openFailureTimeout) Temporary() bool { return true }
