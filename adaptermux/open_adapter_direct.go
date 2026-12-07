package adaptermux

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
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

	// OnConnectionLost receives the first terminal loss ("adapter_connection_lost"
	// or "proxy_listener_failed"). It must not block or call back into the mux
	// or listener. With no callback the mux reconnects in place.
	OnConnectionLost func(reason string)
}

// AdapterDirectConfigError marks a configuration rejected before dialing.
type AdapterDirectConfigError struct{ err error }

func (e *AdapterDirectConfigError) Error() string { return e.err.Error() }

func (e *AdapterDirectConfigError) Unwrap() error { return e.err }

// OpenAdapterDirect opens an adapter-direct transport and returns its
// per-generation transaction classifier and a close function. The close
// function also shuts down the optional proxy listener and passive transport.
// Adapter-direct endpoints are written back as a canonical protocol, network
// and address. Other transport protocols return nil results and no error.
func OpenAdapterDirect(ctx context.Context, settings *AdapterDirectSettings) (transport.RawTransport, *Mux, func() error, error) {
	normalized, err := normalizeAdapterDirectEndpoint(adapterDirectEndpoint{
		Protocol: settings.Protocol, Network: settings.Network, Address: settings.Address,
	})
	if err != nil {
		return nil, nil, nil, &AdapterDirectConfigError{err}
	}
	if normalized.Protocol != adapterDirectProtocol && normalized.Protocol != adapterDirectENSProtocol {
		return nil, nil, nil, nil
	}
	settings.Protocol, settings.Network, settings.Address = normalized.Protocol, normalized.Network, normalized.Address
	network, address := normalized.Network, normalized.Address
	if address == "" {
		err := fmt.Errorf("adapter-direct requires an address (e.g. adapter-direct://boiler.local:9999): %w", ebuserrors.ErrInvalidPayload)
		return nil, nil, nil, &AdapterDirectConfigError{err}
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
		Logger:             settings.Logger,
	}
	phantomRejectBytes := "0x71"
	if settings.PhantomInitiatorRejectBytes != nil {
		phantomRejectBytes = *settings.PhantomInitiatorRejectBytes
	}
	phantomBytes, err := parseHexByteList(phantomRejectBytes)
	if err != nil {
		err := fmt.Errorf("invalid -phantom-initiator-reject-bytes %q: %w", phantomRejectBytes, err)
		return nil, nil, nil, &AdapterDirectConfigError{err}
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
		return nil, nil, nil, &AdapterDirectConfigError{err}
	}
	if muxCfg.WriteTimeout == 0 {
		muxCfg.WriteTimeout = 5 * time.Second
	}

	if envMode := os.Getenv(v8classifier.EnvVarName); envMode != "" {
		parsedMode, err := v8classifier.ParseMode(envMode)
		if err != nil {
			err := fmt.Errorf("invalid %s=%q (expected off|shadow|enforce): %w", v8classifier.EnvVarName, envMode, err)
			return nil, nil, nil, &AdapterDirectConfigError{err}
		}
		muxCfg.V8ClassifierMode = parsedMode
		if parsedMode != v8classifier.ModeOff {
			log.Printf("v8 classifier enabled: mode=%s", parsedMode)
		}
	}

	mux := New(muxCfg)
	var proxyListenerLost func()
	if owner := settings.OnConnectionLost; owner != nil {
		var connectionLostOnce sync.Once
		report := func(reason string) {
			connectionLostOnce.Do(func() { owner(reason) })
		}
		mux.SetConnectionLostCallback(func() { report("adapter_connection_lost") })
		proxyListenerLost = func() { report("proxy_listener_failed") }
	}

	var passive transport.RawTransport
	if settings.BroadcastListen {
		passive = mux.PassiveTransport()
	}

	var proxyListener *ProxyListener
	var closeOnce sync.Once
	var closeErr error
	closer := func() error {
		closeOnce.Do(func() {
			if proxyListener != nil {
				if err := proxyListener.Close(); err != nil {
					log.Printf("adapter-direct: proxyListener.Close: %v", err)
				}
			}
			if passive != nil {
				_ = passive.Close()
			}
			closeErr = mux.Close()
		})
		return closeErr
	}

	if err := mux.Start(ctx); err != nil {
		_ = closer()
		return nil, nil, nil, fmt.Errorf("start multiplexer: %w", err)
	}
	log.Printf("adapter-direct: connected to %s/%s", network, address)

	if settings.ProxyListenAddr != "" {
		var onProxyFatal func(error)
		if proxyListenerLost != nil {
			onProxyFatal = func(err error) {
				mux.RetireManagedProxySessions()
				log.Printf("adapter-direct: proxy listener failed: %v", err)
				proxyListenerLost()
			}
		}
		pl, err := NewProxyListenerWithFatalCallback(ctx, mux, settings.ProxyListenAddr, log.Default(), onProxyFatal)
		if err != nil {
			if cerr := closer(); cerr != nil {
				log.Printf("adapter-direct: mux.Close after proxy-listener error: %v", cerr)
			}
			return nil, nil, nil, fmt.Errorf("proxy listener: %w", err)
		}
		proxyListener = pl
		log.Printf("adapter-direct: proxy listener on %s", pl.Addr())
	}

	if passive != nil {
		settings.PassiveTransport = passive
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

type adapterDirectEndpoint struct {
	Protocol string
	Network  string
	Address  string
}

func normalizeAdapterDirectEndpoint(config adapterDirectEndpoint) (adapterDirectEndpoint, error) {
	config.Protocol = canonicalTransportProtocol(config.Protocol)
	config.Network = strings.ToLower(strings.TrimSpace(config.Network))
	config.Address = strings.TrimSpace(config.Address)

	if !strings.Contains(config.Address, "://") && !isSerialEndpointForm(config.Address) {
		if config.Protocol == "" {
			config.Protocol = "enh"
		}
		serial, isSerial, err := normalizeSerialDeviceConfig(config)
		if err != nil {
			return adapterDirectEndpoint{}, fmt.Errorf("invalid gateway transport endpoint: %w: %w", ebuserrors.ErrInvalidPayload, err)
		}
		if isSerial {
			return serial, nil
		}
		if isAdapterDirectTransportProtocol(config.Protocol) &&
			(config.Network == "" || (config.Network == "unix" && strings.Contains(config.Address, ":"))) {
			config.Network = "tcp"
		}
		return config, nil
	}

	protocol, network, address, err := parseTransportEndpoint(config.Address, config.Protocol)
	if err != nil {
		return adapterDirectEndpoint{}, fmt.Errorf("invalid gateway transport endpoint: %w: %w", ebuserrors.ErrInvalidPayload, err)
	}
	config.Protocol = protocol
	config.Network = network
	config.Address = address
	return config, nil
}

// normalizeSerialDeviceConfig resolves a bare device path, or an explicit serial
// network, to the adapter-direct path. Only the embedded adapter mux owns a
// serial device, and only the enhanced protocols run over one.
func normalizeSerialDeviceConfig(config adapterDirectEndpoint) (adapterDirectEndpoint, bool, error) {
	explicit := config.Network == NetworkSerial
	if !explicit && ((config.Network != "" && config.Network != "unix") || !isSerialDevicePath(config.Address)) {
		return config, false, nil
	}
	protocol, ok := serialAdapterDirectProtocol(config.Protocol)
	if !ok {
		if explicit {
			return config, false, fmt.Errorf("protocol %q cannot use a serial device", config.Protocol)
		}
		return config, false, nil
	}
	if !path.IsAbs(config.Address) {
		return config, false, fmt.Errorf("serial device path %q is not absolute", config.Address)
	}
	config.Protocol = protocol
	config.Network = NetworkSerial
	return config, true, nil
}

func serialAdapterDirectProtocol(protocol string) (string, bool) {
	switch protocol {
	case "enh", adapterDirectProtocol:
		return adapterDirectProtocol, true
	case "ens", adapterDirectENSProtocol:
		return adapterDirectENSProtocol, true
	default:
		return "", false
	}
}

// isSerialEndpointForm recognizes the path-only URI form, such as
// ens:/dev/ttyUSB0. A host:port address cannot match: it has no slash.
func isSerialEndpointForm(address string) bool {
	scheme, rest, ok := strings.Cut(address, ":")
	return ok && isSerialCapableScheme(strings.ToLower(scheme)) && isSerialDevicePath(rest)
}

func isSerialCapableScheme(scheme string) bool {
	switch scheme {
	case "enh", "ens", "adapter-direct", "adapter-direct-ens":
		return true
	default:
		return false
	}
}

// isSerialDevicePath distinguishes a serial device from a Unix socket: any path
// under /dev/ qualifies even while its device is unplugged, any other path only
// while it resolves to a character device.
func isSerialDevicePath(devicePath string) bool {
	if !path.IsAbs(devicePath) {
		return false
	}
	devicePath = path.Clean(devicePath)
	if strings.HasPrefix(devicePath, "/dev/") {
		return true
	}
	info, err := os.Stat(devicePath)
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func isAdapterDirectTransportProtocol(protocol string) bool {
	protocol = canonicalTransportProtocol(protocol)
	return protocol == adapterDirectProtocol || protocol == adapterDirectENSProtocol
}

func canonicalTransportProtocol(protocol string) string {
	switch normalized := strings.ToLower(strings.TrimSpace(protocol)); normalized {
	case "ebusd":
		return "ebusd-tcp"
	default:
		return normalized
	}
}

func parseTransportEndpoint(endpoint string, fallbackProtocol string) (string, string, string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", "", "", fmt.Errorf("gateway transport endpoint parse failed %q: %w", endpoint, err)
	}

	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme == "" {
		return "", "", "", fmt.Errorf("gateway transport endpoint missing scheme %q", endpoint)
	}

	protocol := fallbackProtocol
	switch scheme {
	case "enh":
		protocol = "enh"
	case "ens":
		// ENS and ENH differ by speed on serial devices. A network ENS
		// endpoint uses ENH.
		protocol = "enh"
	case "udp-plain":
		protocol = "udp-plain"
	case "tcp-plain":
		protocol = "tcp-plain"
	case "ebusd", "ebusd-tcp":
		protocol = "ebusd-tcp"
	case "tcp":
		if protocol == "" {
			protocol = "tcp-plain"
		}
	case "unix":
	case "adapter-direct":
		protocol = adapterDirectProtocol
	case "adapter-direct-ens":
		protocol = adapterDirectENSProtocol
	default:
		return "", "", "", fmt.Errorf("gateway transport endpoint unsupported scheme %q", scheme)
	}

	network := ""
	address := ""
	switch {
	case parsed.Host != "":
		network = "tcp"
		if scheme == "udp-plain" {
			network = "udp"
		}
		address = strings.TrimSpace(parsed.Host)
	case parsed.Path != "" && parsed.Path != "/":
		network = "unix"
		address = strings.TrimSpace(parsed.Path)
		if isSerialCapableScheme(scheme) && isSerialDevicePath(address) {
			if parsed.RawQuery != "" || parsed.Fragment != "" {
				return "", "", "", fmt.Errorf("gateway transport endpoint %q has a query or fragment on a serial device path", endpoint)
			}
			network = NetworkSerial
			protocol = adapterDirectProtocol
			if scheme == "ens" || scheme == "adapter-direct-ens" {
				protocol = adapterDirectENSProtocol
			}
		}
	default:
		return "", "", "", fmt.Errorf("gateway transport endpoint %q missing host or unix path", endpoint)
	}

	if scheme == "tcp" && network != "tcp" {
		return "", "", "", fmt.Errorf("gateway transport endpoint %q missing tcp host", endpoint)
	}
	if scheme == "udp-plain" && network != "udp" {
		return "", "", "", fmt.Errorf("gateway transport endpoint %q missing udp host", endpoint)
	}
	if scheme == "tcp-plain" && network != "tcp" {
		return "", "", "", fmt.Errorf("gateway transport endpoint %q missing tcp host", endpoint)
	}
	if scheme == "unix" && network != "unix" {
		return "", "", "", fmt.Errorf("gateway transport endpoint %q missing unix path", endpoint)
	}
	if network == "tcp" || network == "udp" {
		if err := validateNetworkTransportHostPort(address); err != nil {
			return "", "", "", fmt.Errorf("gateway transport endpoint %q invalid %s host:port: %w", endpoint, network, err)
		}
	}
	if protocol == "" {
		protocol = "enh"
	}

	return protocol, network, address, nil
}

func validateNetworkTransportHostPort(address string) error {
	host, portText, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		return err
	}
	if strings.TrimSpace(host) == "" {
		return errors.New("host is empty")
	}
	port, err := strconv.ParseUint(strings.TrimSpace(portText), 10, 16)
	if err != nil || port == 0 {
		return fmt.Errorf("port %q is not in numeric range 1..65535", portText)
	}
	return nil
}
