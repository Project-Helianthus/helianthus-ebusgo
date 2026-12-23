package adaptermux

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

const (
	adapterDirectProtocol    = "adapter-direct"
	adapterDirectENSProtocol = "adapter-direct-ens"
)

// AdapterMuxTiming holds the three adapter-mux timing flag values.
type AdapterMuxTiming struct {
	IdleReleaseGrace     time.Duration
	MaxOwnershipDuration time.Duration
	ReadTimeout          time.Duration
}

// AdapterDirectSettings holds the existing adapter-direct settings for one
// transport generation.
type AdapterDirectSettings struct {
	Protocol     string
	Network      string
	Address      string
	DialTimeout  time.Duration
	WriteTimeout time.Duration

	// Timing defaults to 200ms idle grace, 10s ownership and 50ms reads when nil.
	Timing *AdapterMuxTiming

	// An empty address disables the proxy listener.
	ProxyListenAddr string

	// Nil selects the default "0x71". An empty string disables filtering.
	PhantomInitiatorRejectBytes *string

	// BroadcastListen opens the passive stream before the mux starts.
	// OpenAdapterDirect sets PassiveTransport on success when enabled.
	BroadcastListen  bool
	PassiveTransport transport.RawTransport

	AdapterStepMemory  *AdapterStepMemory
	BlackholeThreshold time.Duration
	Logger             *log.Logger

	// Carry keeps lifetime diagnostics and supplies the shared step memory
	// when set, taking precedence over AdapterStepMemory.
	Carry *Carry

	// OnConnectionLost receives the first terminal loss ("adapter_connection_lost"
	// or "proxy_listener_failed"). It must not block or call back into the mux
	// or listener. The returned mux also exposes the loss through Lost.
	OnConnectionLost func(reason string)
}

// AdapterDirectConfigError marks a configuration rejected before dialing.
type AdapterDirectConfigError struct{ err error }

func (e *AdapterDirectConfigError) Error() string { return e.err.Error() }

func (e *AdapterDirectConfigError) Unwrap() error { return e.err }

// OpenAdapterDirect opens an adapter-direct transport and returns its mux and
// a close function. The mux provides the transaction classifier and generation
// health. The close function also shuts down the optional proxy listener and
// passive transport.
// Adapter-direct endpoints are written back as a canonical protocol, network
// and address. Other transport protocols return nil results and no error.
func OpenAdapterDirect(ctx context.Context, settings *AdapterDirectSettings) (_ transport.RawTransport, _ *Mux, _ func() error, openErr error) {
	normalized, err := engine.NormalizeTransportConfig(engine.TransportConfig{
		Protocol: engine.TransportProtocol(settings.Protocol), Network: settings.Network, Address: settings.Address,
	})
	if err != nil {
		return nil, nil, nil, rejectAdapterDirectConfig(err)
	}
	if normalized.Protocol != adapterDirectProtocol && normalized.Protocol != adapterDirectENSProtocol {
		return nil, nil, nil, nil
	}
	settings.Protocol, settings.Network, settings.Address = string(normalized.Protocol), normalized.Network, normalized.Address
	network, address := normalized.Network, normalized.Address
	if address == "" {
		err := fmt.Errorf("adapter-direct requires an address (e.g. adapter-direct://boiler.local:9999): %w", ebuserrors.ErrInvalidPayload)
		return nil, nil, nil, rejectAdapterDirectConfig(err)
	}

	adapterProtocol := "enh"
	if normalized.Protocol == adapterDirectENSProtocol {
		adapterProtocol = "ens"
	}
	muxCfg := Config{
		Protocol:           adapterProtocol,
		Network:            network,
		Address:            address,
		DialTimeout:        settings.DialTimeout,
		WriteTimeout:       settings.WriteTimeout,
		AdapterStepMemory:  settings.AdapterStepMemory,
		BlackholeThreshold: settings.BlackholeThreshold,
	}
	phantomRejectBytes := "0x71"
	if settings.PhantomInitiatorRejectBytes != nil {
		phantomRejectBytes = *settings.PhantomInitiatorRejectBytes
	}
	phantomBytes, err := parseHexByteList(phantomRejectBytes)
	if err != nil {
		err := fmt.Errorf("invalid -phantom-initiator-reject-bytes %q: %w", phantomRejectBytes, err)
		return nil, nil, nil, rejectAdapterDirectConfig(err)
	}
	if len(phantomBytes) != 0 {
		muxCfg.IsKnownInitiatorByte = func(b byte) bool {
			for _, rejected := range phantomBytes {
				if rejected == b {
					return false
				}
			}
			return true
		}
	}
	if muxCfg.DialTimeout == 0 {
		muxCfg.DialTimeout = 5 * time.Second
	}
	timing := AdapterMuxTiming{200 * time.Millisecond, 10 * time.Second, 50 * time.Millisecond}
	if settings.Timing != nil {
		timing = *settings.Timing
	}
	if err := timing.apply(&muxCfg); err != nil {
		return nil, nil, nil, rejectAdapterDirectConfig(err)
	}
	if muxCfg.WriteTimeout == 0 {
		muxCfg.WriteTimeout = 5 * time.Second
	}

	if envMode := os.Getenv(v8classifier.EnvVarName); envMode != "" {
		parsedMode, err := v8classifier.ParseMode(envMode)
		if err != nil {
			err := fmt.Errorf("invalid %s=%q (expected off|shadow|enforce): %w", v8classifier.EnvVarName, envMode, err)
			return nil, nil, nil, rejectAdapterDirectConfig(err)
		}
		muxCfg.V8ClassifierMode = parsedMode
		if parsedMode != v8classifier.ModeOff {
			log.Printf("v8 classifier enabled: mode=%s", parsedMode)
		}
	}

	trace := &handshakeTrace{}
	muxCfg.Logger = trace.logger(settings.Logger)
	defer func() { openErr = trace.finish(openErr) }()
	carry := settings.Carry
	if carry != nil {
		muxCfg.AdapterStepMemory = carry.StepMemory()
	}
	ctx, cancel := context.WithCancel(ctx)
	health := &generationHealth{
		cancel:           cancel,
		lost:             make(chan transport.LossTrigger, 1),
		onConnectionLost: settings.OnConnectionLost,
	}
	ctx = context.WithValue(ctx, generationHealthKey{}, health)
	mux := New(muxCfg)
	var lossesBefore uint64
	if carry != nil {
		lossesBefore = carry.upstreamLossCount()
		mux.upstreamLost = carry.noteUpstreamLost
		mux.sharedSessionSeq = &carry.sessionSeq
	}
	mux.SetConnectionLostCallback(func() {
		if health.lossClaimed.CompareAndSwap(false, true) {
			health.publishLoss(transport.LossTriggerAdapterConnectionLost)
		}
	})

	var passive transport.RawTransport
	if settings.BroadcastListen {
		passive = mux.PassiveTransport()
	}

	var closeOnce sync.Once
	var closeErr error
	var opened bool
	closer := func() error {
		closeOnce.Do(func() {
			defer cancel()
			if health.proxy != nil {
				if err := health.proxy.Close(); err != nil {
					log.Printf("adapter-direct: proxyListener.Close: %v", err)
				}
			}
			if passive != nil {
				_ = passive.Close()
			}
			closeErr = mux.Close()
			if opened {
				carry.Retire(mux)
			}
		})
		return closeErr
	}

	if err := mux.Start(ctx); err != nil {
		_ = closer()
		return nil, nil, nil, fmt.Errorf("start multiplexer: %w", err)
	}
	log.Printf("adapter-direct: connected to %s/%s", network, address)

	if settings.ProxyListenAddr != "" {
		onProxyFatal := func(err error) {
			// Claim first, but publish only after retiring existing sessions.
			// An upstream callback can lose the claim without waiting for them.
			first := health.lossClaimed.CompareAndSwap(false, true)
			mux.RetireManagedProxySessions()
			log.Printf("adapter-direct: proxy listener failed: %v", err)
			if first {
				health.publishLoss(transport.LossTriggerProxyListenerFailed)
			}
		}
		pl, err := NewProxyListenerWithFatalCallback(ctx, mux, settings.ProxyListenAddr, log.Default(), onProxyFatal)
		if err != nil {
			if cerr := closer(); cerr != nil {
				log.Printf("adapter-direct: mux.Close after proxy-listener error: %v", cerr)
			}
			return nil, nil, nil, fmt.Errorf("proxy listener: %w", err)
		}
		health.proxy = pl
		log.Printf("adapter-direct: proxy listener on %s", pl.Addr())
	}

	if passive != nil {
		settings.PassiveTransport = passive
	}
	opened = true
	if carry != nil {
		carry.noteUpstreamConnected(lossesBefore)
	}
	return mux.ActiveTransport(), mux, closer, nil
}

func (timing AdapterMuxTiming) apply(cfg *Config) error {
	if timing.IdleReleaseGrace <= 0 || timing.MaxOwnershipDuration <= 0 || timing.ReadTimeout <= 0 {
		return fmt.Errorf("adapter mux timing durations must be positive")
	}
	cfg.IdleReleaseGrace = timing.IdleReleaseGrace
	cfg.MaxOwnershipDuration = timing.MaxOwnershipDuration
	cfg.ReadTimeout = timing.ReadTimeout
	return nil
}

func parseHexByteList(value string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parts := strings.Split(value, ",")
	out := make([]byte, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		hex := part
		if strings.HasPrefix(strings.ToLower(part), "0x") {
			hex = part[2:]
		}
		parsed, err := strconv.ParseUint(hex, 16, 8)
		if err != nil {
			return nil, fmt.Errorf("invalid hex byte %q: %w", part, err)
		}
		out = append(out, byte(parsed))
	}
	return out, nil
}
