package engine

import (
	"errors"
	"fmt"
	"strings"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
)

// NormalizeTransportConfig resolves endpoint syntax to a protocol, network
// and address for both transport openers.
func NormalizeTransportConfig(config TransportConfig) (TransportConfig, error) {
	return normalizeTransportConfig(config)
}

// ValidateTransportSettings fills empty endpoint fields from DefaultConfig
// and validates the normalized settings before a dial. A pre-set transport
// has no endpoint settings to validate.
func ValidateTransportSettings(cfg Config) (TransportConfig, error) {
	config := cfg.TransportConfig
	if cfg.Transport != nil {
		return config, nil
	}
	defaults := DefaultConfig().TransportConfig
	if config.Protocol == "" {
		config.Protocol = defaults.Protocol
	}
	if config.Network == "" {
		config.Network = defaults.Network
	}
	if config.Address == "" {
		config.Address = defaults.Address
	}
	config, err := NormalizeTransportConfig(config)
	if err != nil {
		return config, RejectConfig(err)
	}
	if config.Network == "" {
		return config, RejectConfig(fmt.Errorf("gateway transport missing network: %w", ebuserrors.ErrInvalidPayload))
	}
	if config.Address == "" {
		return config, RejectConfig(fmt.Errorf("gateway transport missing address: %w", ebuserrors.ErrInvalidPayload))
	}
	switch config.Protocol {
	case TransportENH, TransportENS, TransportTCPPlain, TransportEbusdTCP:
		return config, nil
	case TransportUDPPlain:
		switch config.Network {
		case "udp", "udp4", "udp6":
			return config, nil
		}
		return config, RejectConfig(fmt.Errorf("gateway transport %q requires a udp network: %w", config.Protocol, ebuserrors.ErrInvalidPayload))
	}
	return config, RejectConfig(fmt.Errorf("gateway transport unsupported protocol %q: %w", config.Protocol, ebuserrors.ErrInvalidPayload))
}

// HandshakeOutcome records the INIT attempts, features from replies that did
// not confirm the requested features, and classes of failed INIT payloads.
type HandshakeOutcome struct {
	Attempts int
	Features []byte
	Payloads []string
}

func (outcome HandshakeOutcome) String() string {
	features := "none"
	if len(outcome.Features) > 0 {
		values := make([]string, len(outcome.Features))
		for i, value := range outcome.Features {
			values[i] = fmt.Sprintf("0x%02X", value)
		}
		features = strings.Join(values, "/")
	}
	payloads := "none"
	if len(outcome.Payloads) > 0 {
		payloads = strings.Join(outcome.Payloads, "/")
	}
	return fmt.Sprintf("init_attempts=%d, features_seen=%s, payload_class=%s", outcome.Attempts, features, payloads)
}

// HandshakeFailure preserves the cause of an open failure and carries the INIT
// outcome separately.
type HandshakeFailure struct {
	Cause   error
	Outcome HandshakeOutcome
}

func (failure *HandshakeFailure) Error() string { return failure.Cause.Error() }

func (failure *HandshakeFailure) Unwrap() error { return failure.Cause }

// HandshakeText returns the handshake log field, including its leading
// separator, or an empty string if err carries no handshake outcome.
func HandshakeText(err error) string {
	var failure *HandshakeFailure
	if !errors.As(err, &failure) {
		return ""
	}
	return ", handshake=(" + failure.Outcome.String() + ")"
}

var handshakePayloadClasses = []struct {
	sentinel error
	class    string
}{
	{ebuserrors.ErrInvalidPayload, "invalid_payload"},
	{ebuserrors.ErrTimeout, "timeout"},
	{ebuserrors.ErrTransportClosed, "transport_closed"},
	{ebuserrors.ErrAdapterHostError, "adapter_host_error"},
	{ebuserrors.ErrAdapterReset, "adapter_reset"},
}

func handshakePayloadClass(err error) string {
	for _, entry := range handshakePayloadClasses {
		if errors.Is(err, entry.sentinel) {
			return entry.class
		}
	}
	return "failed"
}

// HandshakePayloadClassText classifies an INIT failure reported in a mux log
// line by the sentinel text it contains.
func HandshakePayloadClassText(line string) string {
	for _, entry := range handshakePayloadClasses {
		if strings.Contains(line, entry.sentinel.Error()) {
			return entry.class
		}
	}
	return "failed"
}
