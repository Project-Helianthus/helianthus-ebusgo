package engine

import (
	"context"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// OpenTransport opens and initializes the active transport for an instance.
// When cfg.Transport is set, it initializes and returns that transport.
// The returned close function closes the transport.
func OpenTransport(ctx context.Context, cfg Config) (transport.RawTransport, func() error, error) {
	return openTransport(ctx, cfg, nil)
}

// OpenTransportWithENHConnWrapper opens and initializes a transport like
// OpenTransport. For an engine-dialed ENH endpoint it calls wrap once after
// a successful dial and TCP setup, before INIT. ENS endpoints (including
// ens:// URIs that use ENH framing), other protocols, and a supplied
// cfg.Transport bypass wrap. Pass the original endpoint settings so the
// opener can distinguish ENS URIs before normalization.
//
// A nil wrap leaves the connection unchanged. Otherwise wrap must return a
// non-nil net.Conn over the supplied connection and forward deadlines and
// Close to it. The engine owns the connection and closes through the wrapper
// if initialization fails or the caller invokes the returned close function.
func OpenTransportWithENHConnWrapper(ctx context.Context, cfg Config, wrap func(net.Conn) net.Conn) (transport.RawTransport, func() error, error) {
	return openTransport(ctx, cfg, wrap)
}

func openTransport(ctx context.Context, cfg Config, wrap func(net.Conn) net.Conn) (transport.RawTransport, func() error, error) {
	if cfg.Transport != nil {
		if err := initTransportIfSupported(cfg.Transport); err != nil {
			return nil, nil, err
		}
		return cfg.Transport, cfg.Transport.Close, nil
	}

	if ctx == nil {
		ctx = context.Background()
	}

	config, err := ValidateTransportSettings(cfg)
	if err != nil {
		return nil, nil, err
	}
	config = clampEbusdTCPTimeouts(config, cfg.ScanRequestTimeout)

	dial := config.Dial
	if dial == nil {
		dial = dialContext
	}

	conn, err := dial(ctx, config.Network, config.Address, config.DialTimeout)
	if err != nil {
		return nil, nil, fmt.Errorf("gateway transport dial failed: %w", err)
	}

	if wrap != nil && config.Protocol == TransportENH && !hasENSEndpointScheme(cfg.TransportConfig.Address) {
		// The ENH constructor's TCP setup requires the concrete connection.
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetNoDelay(true)
		}
		conn = wrap(conn)
	}

	transportLayer, err := transportFromConn(config.Protocol, conn, config.ReadTimeout, config.WriteTimeout)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	if err := initTransportIfSupported(transportLayer); err != nil {
		_ = conn.Close()
		if config.Protocol == TransportENH || config.Protocol == TransportENS {
			err = &HandshakeFailure{
				Cause:   err,
				Outcome: HandshakeOutcome{Attempts: 1, Payloads: []string{handshakePayloadClass(err)}},
			}
		}
		return nil, nil, err
	}

	// Close through the protocol transport, not just its underlying socket.
	// Stateful transports such as ebusd-tcp have local waiters that are woken
	// only when their Close method marks the transport closed and broadcasts.
	return transportLayer, transportLayer.Close, nil
}

func clampEbusdTCPTimeouts(config TransportConfig, scanRequestTimeout time.Duration) TransportConfig {
	minTimeout := scanRequestTimeout
	switch config.Protocol {
	case TransportEbusdTCP, TransportENH, TransportENS, TransportUDPPlain, TransportTCPPlain:
	default:
		return config
	}

	if minTimeout <= 0 {
		if config.Protocol != TransportEbusdTCP {
			return config
		}
		minTimeout = 400 * time.Millisecond
	}
	if config.Protocol == TransportEbusdTCP && minTimeout < 400*time.Millisecond {
		minTimeout = 400 * time.Millisecond
	}

	if config.ReadTimeout <= 0 || config.ReadTimeout < minTimeout {
		config.ReadTimeout = minTimeout
	}
	if config.WriteTimeout <= 0 || config.WriteTimeout < minTimeout {
		config.WriteTimeout = minTimeout
	}
	return config
}

type initTransport interface {
	Init(features byte) (byte, error)
}

func initTransportIfSupported(tr transport.RawTransport) error {
	initializer, ok := tr.(initTransport)
	if !ok {
		return nil
	}
	// Request additional infos (bit0) during INIT.
	// Some adapters gate optional capabilities behind this feature flag.
	const defaultInitFeatures = byte(0x01)
	features, err := initializer.Init(defaultInitFeatures)
	if err != nil {
		return fmt.Errorf("gateway transport init failed: %w", err)
	}
	log.Printf("gateway: transport INIT succeeded, upstream features=0x%02X", features)
	return nil
}
