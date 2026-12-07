package engine

import (
	"context"
	"errors"
	"net"
	"os"
	"regexp"
	"strings"
	"syscall"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// RejectedConfig marks a configuration error from local validation before a dial.
// It preserves the validation error's text and unwraps to that error.
type RejectedConfig struct{ err error }

func (rejection *RejectedConfig) Error() string { return rejection.err.Error() }

func (rejection *RejectedConfig) Unwrap() error { return rejection.err }

// RejectConfig marks a local validation error as a rejected configuration.
func RejectConfig(err error) error {
	if err == nil {
		return nil
	}
	return &RejectedConfig{err: err}
}

// IsRejectedConfig reports whether err wraps or is a rejected configuration.
func IsRejectedConfig(err error) bool {
	var rejection *RejectedConfig
	return errors.As(err, &rejection)
}

// OpenFailureClass returns the closed error class of one transport attempt.
// A configuration rejected by local validation has class config_rejected.
func OpenFailureClass(err error) string {
	var opErr *net.OpError
	switch {
	case err == nil:
		return "none"
	case IsRejectedConfig(err):
		return "config_rejected"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	case errors.Is(err, transport.ErrDriverSafetyQuarantined):
		return "close_unconfirmed"
	case errors.Is(err, transport.ErrDriverStopTimeout):
		return "drain_timeout"
	case errors.As(err, &opErr) && opErr.Op == "listen":
		return "proxy_listen_failed"
	case errors.As(err, &opErr) && opErr.Op == "dial":
		switch {
		case errors.Is(err, syscall.ECONNREFUSED):
			return "dial_refused"
		case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
			return "dial_unreachable"
		case opErr.Timeout():
			return "dial_timeout"
		}
		return "dial_failed"
	case errors.Is(err, ebuserrors.ErrTimeout):
		return "handshake_timeout"
	case errors.Is(err, ebuserrors.ErrInvalidPayload):
		return "invalid_payload"
	case errors.Is(err, ebuserrors.ErrTransportClosed):
		return "transport_closed"
	case errors.Is(err, transport.ErrDriverUnavailable):
		return "runtime_unavailable"
	}
	return "start_failed"
}

const openFailureCauseLimit = 160

// openFailureEndpointLike matches URIs, user@host forms, bracketed IPv6
// literals, IPv4 literals and host:port pairs in cause text.
var openFailureEndpointLike = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://\S*|\S+@\S+|\[[0-9a-f:.%]*\](:[0-9]+)?|\b[0-9]{1,3}(\.[0-9]{1,3}){3}(:[0-9]+)?\b|\b[a-z0-9-]+(\.[a-z0-9-]+)*:[0-9]{1,5}\b`)

// OpenFailureCause returns the innermost cause of a failed transport attempt
// as a single line of at most 160 bytes, with endpoint-like text redacted.
func OpenFailureCause(err error) string {
	if err == nil {
		return ""
	}
	var text string
	var sysErr *os.SyscallError
	var dnsErr *net.DNSError
	var opErr *net.OpError
	switch {
	case errors.As(err, &sysErr):
		text = sysErr.Error()
	case errors.As(err, &dnsErr):
		text = "lookup: " + dnsErr.Err
	default:
		if errors.As(err, &opErr) && opErr.Err != nil {
			err = opErr.Err
		}
		cause := innermostOpenFailure(err)
		if addrErr, ok := cause.(*net.AddrError); ok {
			text = addrErr.Err
		} else {
			text = cause.Error()
		}
	}
	text = openFailureEndpointLike.ReplaceAllString(text, "<redacted>")
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > openFailureCauseLimit {
		text = text[:openFailureCauseLimit]
	}
	return text
}

// innermostOpenFailure follows the wrap chain to its end, choosing the first
// non-nil wrapped error at each multi-error wrap.
func innermostOpenFailure(err error) error {
	for depth := 0; depth < 32; depth++ {
		var next error
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			next = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, candidate := range wrapped.Unwrap() {
				if candidate != nil {
					next = candidate
					break
				}
			}
		}
		if next == nil {
			return err
		}
		err = next
	}
	return err
}
