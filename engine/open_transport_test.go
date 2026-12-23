package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

const testSerialDevice = "/dev/ttyUSB0"

type openTransportEndpoint struct {
	name     string
	config   TransportConfig
	protocol TransportProtocol
	network  string
	address  string
}

func TestOpenTransportEndpoints(t *testing.T) {
	const byID = "/dev/serial/by-id/usb-EXAMPLE_DEVICE_ID-if00-port0"
	const byPath = "/dev/serial/by-path/platform-example:1.2:1.0-port0"
	for _, tc := range []openTransportEndpoint{
		{"ens path-only", TransportConfig{Address: "ens:" + testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"enh path-only", TransportConfig{Address: "enh:" + testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
		{"ens triple slash", TransportConfig{Address: "ens://" + testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"enh triple slash", TransportConfig{Address: "enh://" + testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
		{"adapter-direct path-only", TransportConfig{Address: "adapter-direct:" + testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
		{"adapter-direct triple slash", TransportConfig{Address: "adapter-direct://" + testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
		{"adapter-direct-ens path-only", TransportConfig{Address: "adapter-direct-ens:" + testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"adapter-direct-ens triple slash", TransportConfig{Address: "adapter-direct-ens://" + testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"upper case scheme", TransportConfig{Address: "ENS:" + testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"by-id", TransportConfig{Address: "ens:" + byID}, transportAdapterDirectENS, TransportNetworkSerial, byID},
		{"by-path with colons", TransportConfig{Address: "ens:" + byPath}, transportAdapterDirectENS, TransportNetworkSerial, byPath},
		{"by-path URI with colons", TransportConfig{Address: "adapter-direct-ens://" + byPath}, transportAdapterDirectENS, TransportNetworkSerial, byPath},
		{"scheme wins over configured protocol", TransportConfig{Protocol: TransportENH, Network: "tcp", Address: "ens:" + testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"bare path adapter-direct", TransportConfig{Protocol: TransportAdapterDirect, Network: "unix", Address: testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
		{"bare path with colons", TransportConfig{Protocol: TransportAdapterDirect, Network: "unix", Address: byPath}, TransportAdapterDirect, TransportNetworkSerial, byPath},
		{"bare path enh default network", TransportConfig{Protocol: TransportENH, Network: "unix", Address: testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
		{"bare path ens", TransportConfig{Protocol: TransportENS, Address: testSerialDevice}, transportAdapterDirectENS, TransportNetworkSerial, testSerialDevice},
		{"explicit serial network", TransportConfig{Protocol: transportAdapterDirectENS, Network: "serial", Address: "/tmp/not-yet-plugged"}, transportAdapterDirectENS, TransportNetworkSerial, "/tmp/not-yet-plugged"},
		{"enh tcp", TransportConfig{Address: "enh://127.0.0.1:19001"}, TransportENH, "tcp", "127.0.0.1:19001"},
		{"ens tcp stays equivalent to enh", TransportConfig{Address: "ens://127.0.0.1:19002"}, TransportENH, "tcp", "127.0.0.1:19002"},
		{"adapter-direct tcp", TransportConfig{Address: "adapter-direct://adapter.example:9999"}, TransportAdapterDirect, "tcp", "adapter.example:9999"},
		{"adapter-direct-ens tcp", TransportConfig{Address: "adapter-direct-ens://adapter.example:9999"}, transportAdapterDirectENS, "tcp", "adapter.example:9999"},
		{"udp-plain", TransportConfig{Address: "udp-plain://203.0.113.10:9999"}, TransportUDPPlain, "udp", "203.0.113.10:9999"},
		{"tcp-plain", TransportConfig{Address: "tcp-plain://203.0.113.10:9999"}, TransportTCPPlain, "tcp", "203.0.113.10:9999"},
		{"enh unix socket uri", TransportConfig{Address: "enh:///var/run/ebusd/ebusd.socket"}, TransportENH, "unix", "/var/run/ebusd/ebusd.socket"},
		{"ens unix socket uri", TransportConfig{Address: "ens:///var/run/ebusd/ebusd.socket"}, TransportENH, "unix", "/var/run/ebusd/ebusd.socket"},
		{"adapter-direct unix socket uri", TransportConfig{Address: "adapter-direct:///var/run/mux.sock"}, TransportAdapterDirect, "unix", "/var/run/mux.sock"},
		{"explicit unix scheme under dev", TransportConfig{Protocol: TransportENH, Address: "unix://" + testSerialDevice}, TransportENH, "unix", testSerialDevice},
		{"ebusd-tcp keeps its unix path", TransportConfig{Address: "ebusd-tcp://" + testSerialDevice}, TransportEbusdTCP, "unix", testSerialDevice},
		{"traversal out of dev", TransportConfig{Address: "enh:///dev/../var/run/ebusd.socket"}, TransportENH, "unix", "/dev/../var/run/ebusd.socket"},
		{"default socket", TransportConfig{Protocol: TransportENH, Network: "unix", Address: "/var/run/ebusd/ebusd.socket"}, TransportENH, "unix", "/var/run/ebusd/ebusd.socket"},
		{"host named like a scheme", TransportConfig{Protocol: TransportAdapterDirect, Address: "enh:9999"}, TransportAdapterDirect, "tcp", "enh:9999"},
		{"bare path under dev with explicit tcp", TransportConfig{Protocol: TransportENH, Network: "tcp", Address: testSerialDevice}, TransportENH, "tcp", testSerialDevice},
		{"plain protocol keeps a bare dev path", TransportConfig{Protocol: TransportEbusdTCP, Network: "unix", Address: testSerialDevice}, TransportEbusdTCP, "unix", testSerialDevice},
		{"explicit ENS", TransportConfig{Protocol: TransportENS, Network: " TCP ", Address: " 127.0.0.1:19002 "}, TransportENS, "tcp", "127.0.0.1:19002"},
		{"ebusd alias", TransportConfig{Address: "ebusd://127.0.0.1:8888"}, TransportEbusdTCP, "tcp", "127.0.0.1:8888"},
		{"empty protocol defaults to ENH", TransportConfig{Network: "tcp", Address: "127.0.0.1:19001"}, TransportENH, "tcp", "127.0.0.1:19001"},
		{"unknown protocol", TransportConfig{Protocol: "bogus-transport-xyz", Network: "tcp", Address: "127.0.0.1:19001"}, "bogus-transport-xyz", "tcp", "127.0.0.1:19001"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkOpenTransportEndpoint(t, tc) })
	}
}

func TestOpenTransportFileTypeOutsideDev(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires Unix character device and socket fixtures")
	}
	dir, err := os.MkdirTemp("", "ens")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	link := filepath.Join(dir, "adapter")
	if err := os.Symlink(os.DevNull, link); err != nil {
		t.Fatal(err)
	}
	checkOpenTransportEndpoint(t, openTransportEndpoint{
		"character device symlink", TransportConfig{Address: "ens://" + link}, transportAdapterDirectENS, TransportNetworkSerial, link,
	})

	socket := filepath.Join(dir, "socket")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	checkOpenTransportEndpoint(t, openTransportEndpoint{
		"Unix socket", TransportConfig{Address: "ens://" + socket}, TransportENH, "unix", socket,
	})
}

func checkOpenTransportEndpoint(t *testing.T, tc openTransportEndpoint) {
	t.Helper()
	checkOpenTransportEndpointUsing(t, tc, OpenTransport)
}

func checkOpenTransportEndpointUsing(t *testing.T, tc openTransportEndpoint, open func(context.Context, Config) (transport.RawTransport, func() error, error)) {
	t.Helper()
	config, err := normalizeTransportConfig(tc.config)
	if err != nil {
		t.Fatal(err)
	}
	if config.Protocol != tc.protocol || config.Network != tc.network || config.Address != tc.address {
		t.Fatalf("normalized = (%q, %q, %q), want (%q, %q, %q)", config.Protocol, config.Network, config.Address, tc.protocol, tc.network, tc.address)
	}

	conn := &openTransportConn{}
	var want transport.RawTransport
	switch tc.protocol {
	case TransportENH, TransportENS:
		want = (*transport.ENHTransport)(nil)
		response := transport.EncodeENH(transport.ENHResResetted, 1)
		conn.read.Write(response[:])
	case TransportUDPPlain:
		want = (*transport.UDPPlainTransport)(nil)
	case TransportTCPPlain:
		want = (*transport.TCPPlainTransport)(nil)
	case TransportEbusdTCP:
		want = (*transport.EbusdTCPTransport)(nil)
	}
	const dialTimeout = 3 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialed := false
	tc.config.DialTimeout = dialTimeout
	tc.config.Dial = func(gotCtx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
		dialed = true
		if gotCtx != ctx || network != tc.network || address != tc.address || timeout != dialTimeout {
			t.Fatalf("dial = (%v, %q, %q, %s), want (%v, %q, %q, %s)", gotCtx, network, address, timeout, ctx, tc.network, tc.address, dialTimeout)
		}
		if tc.protocol == TransportUDPPlain {
			// The framer only needs the concrete connection type. No socket is opened.
			return &net.UDPConn{}, nil
		}
		return conn, nil
	}
	tr, closeFn, err := open(ctx, Config{TransportConfig: tc.config})
	if want == nil {
		wantErr := fmt.Sprintf("gateway transport unsupported protocol %q: %v", tc.protocol, ebuserrors.ErrInvalidPayload)
		checkOpenTransportError(t, tr, closeFn, err, wantErr, ebuserrors.ErrInvalidPayload)
		if dialed || conn.closes != 0 || OpenFailureClass(err) != "config_rejected" {
			t.Fatalf("dialed = %t, closes = %d, class = %q; want no dial, no close, and config_rejected", dialed, conn.closes, OpenFailureClass(err))
		}
		return
	}
	if !dialed {
		t.Fatal("dial was not called")
	}
	if err != nil || reflect.TypeOf(tr) != reflect.TypeOf(want) || closeFn == nil {
		t.Fatalf("OpenTransport = (%T, %v, %v), want (%T, close function, nil)", tr, closeFn != nil, err, want)
	}
	if tc.protocol == TransportENH || tc.protocol == TransportENS {
		init := transport.EncodeENH(transport.ENHReqInit, 1)
		if !bytes.Equal(conn.written.Bytes(), init[:]) || conn.read.Len() != 0 {
			t.Fatalf("INIT written = %x, unread response = %d, want %x and 0", conn.written.Bytes(), conn.read.Len(), init)
		}
	}
	_ = closeFn()
	if tc.protocol != TransportUDPPlain && conn.closes != 1 {
		t.Fatalf("connection closed %d times, want 1", conn.closes)
	}
}

func TestOpenTransportInvalidConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config TransportConfig
		reason string
	}{
		{"serial network with plain protocol", TransportConfig{Protocol: TransportTCPPlain, Network: "serial", Address: testSerialDevice}, `protocol "tcp-plain" cannot use a serial device`},
		{"serial network with relative path", TransportConfig{Protocol: TransportENS, Network: "serial", Address: "dev/ttyUSB0"}, `serial device path "dev/ttyUSB0" is not absolute`},
		{"serial URI with query", TransportConfig{Address: "ens:" + testSerialDevice + "?baud=2400"}, `gateway transport endpoint "ens:/dev/ttyUSB0?baud=2400" has a query or fragment on a serial device path`},
		{"serial URI with fragment", TransportConfig{Address: "enh://" + testSerialDevice + "#x"}, `gateway transport endpoint "enh:///dev/ttyUSB0#x" has a query or fragment on a serial device path`},
		{"relative path URI", TransportConfig{Address: "ens://dev/ttyUSB0"}, `gateway transport endpoint "ens://dev/ttyUSB0" invalid tcp host:port: address dev: missing port in address`},
		{"scheme nested in a URI", TransportConfig{Address: "adapter-direct://ens:" + testSerialDevice}, `gateway transport endpoint "adapter-direct://ens:/dev/ttyUSB0" invalid tcp host:port: port "" is not in numeric range 1..65535`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.config.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
				t.Fatal("dial called with invalid config")
				return nil, nil
			}
			want := fmt.Sprintf("invalid gateway transport endpoint: %v: %s", ebuserrors.ErrInvalidPayload, tc.reason)
			tr, closeFn, err := OpenTransport(context.Background(), Config{TransportConfig: tc.config})
			checkOpenTransportError(t, tr, closeFn, err, want, ebuserrors.ErrInvalidPayload)
		})
	}
}

func TestOpenTransportDefaultsOmittedEndpointFields(t *testing.T) {
	defaults := DefaultConfig().TransportConfig
	for _, tc := range []struct {
		name, network, address string
		config                 TransportConfig
	}{
		{"missing network", defaults.Network, "127.0.0.1:19001", TransportConfig{Address: "127.0.0.1:19001"}},
		{"missing address", "tcp", defaults.Address, TransportConfig{Network: "tcp"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &openTransportConn{}
			response := transport.EncodeENH(transport.ENHResResetted, 1)
			conn.read.Write(response[:])
			dials := 0
			tc.config.Dial = func(_ context.Context, network, address string, _ time.Duration) (net.Conn, error) {
				dials++
				if network != tc.network || address != tc.address {
					t.Fatalf("dial endpoint = %q/%q; want %q/%q", network, address, tc.network, tc.address)
				}
				return conn, nil
			}
			tr, closeFn, err := OpenTransport(context.Background(), Config{TransportConfig: tc.config})
			if err != nil || tr == nil || closeFn == nil || dials != 1 {
				t.Fatalf("OpenTransport = (%T, %t, %v), dials = %d; want open transport and one dial", tr, closeFn != nil, err, dials)
			}
			if err := closeFn(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenTransportConnectionFailures(t *testing.T) {
	dialErr := errors.New("synthetic dial failure")
	for _, tc := range []struct {
		name     string
		protocol TransportProtocol
		network  string
		dialErr  error
		wantErr  string
		cause    error
		closes   int
	}{
		{"dial", TransportENH, "tcp", dialErr, "gateway transport dial failed: synthetic dial failure", dialErr, 0},
		{"framing", TransportUDPPlain, "udp", nil, "gateway transport \"udp-plain\" requires udp connection: " + ebuserrors.ErrInvalidPayload.Error(), ebuserrors.ErrInvalidPayload, 1},
		{"initialization", TransportENH, "tcp", nil, "gateway transport init failed: " + ebuserrors.ErrInvalidPayload.Error(), ebuserrors.ErrInvalidPayload, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &openTransportConn{shortWrite: true}
			cfg := Config{TransportConfig: TransportConfig{
				Protocol: tc.protocol, Network: tc.network, Address: "127.0.0.1:19001",
				Dial: func(ctx context.Context, _ string, _ string, _ time.Duration) (net.Conn, error) {
					if ctx != context.Background() {
						t.Fatalf("nil context passed to OpenTransport produced %v, want background context", ctx)
					}
					if tc.dialErr != nil {
						return nil, tc.dialErr
					}
					return conn, nil
				},
			}}
			tr, closeFn, err := OpenTransport(nil, cfg) //nolint:staticcheck // Exercise the nil-context fallback.
			checkOpenTransportError(t, tr, closeFn, err, tc.wantErr, tc.cause)
			if conn.closes != tc.closes {
				t.Fatalf("connection closed %d times, want %d", conn.closes, tc.closes)
			}
		})
	}
}

func TestOpenTransportPreset(t *testing.T) {
	initErr := errors.New("synthetic init failure")
	closeErr := errors.New("synthetic close failure")
	for _, cause := range []error{nil, initErr} {
		tr := &openTransportPreset{initErr: cause, closeErr: closeErr}
		cfg := Config{Transport: tr, TransportConfig: TransportConfig{
			Address: "invalid-scheme://ignored",
			Dial: func(context.Context, string, string, time.Duration) (net.Conn, error) {
				t.Fatal("dial called for preset transport")
				return nil, nil
			},
		}}
		got, closeFn, err := OpenTransportWithENHConnWrapper(context.Background(), cfg, func(net.Conn) net.Conn {
			t.Fatal("wrapper called for preset transport")
			return nil
		})
		if !bytes.Equal(tr.features, []byte{1}) || tr.closes != 0 {
			t.Fatalf("preset initialized with %x and closed %d times, want [01] and 0", tr.features, tr.closes)
		}
		if cause != nil {
			checkOpenTransportError(t, got, closeFn, err, "gateway transport init failed: synthetic init failure", cause)
			continue
		}
		if got != tr || closeFn == nil || err != nil {
			t.Fatalf("OpenTransport = (%v, %v, %v), want original preset, closer, nil", got, closeFn != nil, err)
		}
		if err := closeFn(); err != closeErr || tr.closes != 1 {
			t.Fatalf("close = %v, calls = %d, want %v and 1", err, tr.closes, closeErr)
		}
	}
	plain := transport.NewLoopback()
	got, closeFn, err := OpenTransport(context.Background(), Config{Transport: plain})
	if got != plain || closeFn == nil || err != nil {
		t.Fatalf("OpenTransport = (%v, %v, %v), want original loopback, closer, nil", got, closeFn != nil, err)
	}
	if err := closeFn(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenTransportEbusdCloseUsesTransport(t *testing.T) {
	conn := &openTransportConn{closeErr: errors.New("synthetic socket close failure")}
	cfg := Config{TransportConfig: TransportConfig{
		Address: "ebusd-tcp://127.0.0.1:8888",
		Dial:    func(context.Context, string, string, time.Duration) (net.Conn, error) { return conn, nil },
	}}
	tr, closeFn, err := OpenTransport(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeFn(); err != nil || conn.closes != 1 {
		t.Fatalf("close = %v, connection closes = %d, want nil and 1", err, conn.closes)
	}
	if _, err := tr.Write([]byte{0}); !errors.Is(err, ebuserrors.ErrTransportClosed) {
		t.Fatalf("write after close = %v, want ErrTransportClosed", err)
	}
}

func TestOpenTransportScanRequestTimeout(t *testing.T) {
	if got := DefaultConfig().ScanRequestTimeout; got != 400*time.Millisecond {
		t.Fatalf("default scan timeout = %s, want 400ms", got)
	}
	if got := applyDefaults(Config{}).ScanRequestTimeout; got != 150*time.Millisecond {
		t.Fatalf("applied scan timeout = %s, want 150ms", got)
	}
	for _, tc := range []struct {
		name                            string
		protocol                        TransportProtocol
		scan, read, write, wantR, wantW time.Duration
	}{
		{"ebusd: unset scan", TransportEbusdTCP, 0, 0, 150 * time.Millisecond, 400 * time.Millisecond, 400 * time.Millisecond},
		{"ebusd: scan under minimum", TransportEbusdTCP, 200 * time.Millisecond, time.Second, -1, time.Second, 400 * time.Millisecond},
		{"ebusd: scan over minimum", TransportEbusdTCP, 2 * time.Second, 150 * time.Millisecond, 3 * time.Second, 2 * time.Second, 3 * time.Second},
		{"enh: scan over transport deadlines", TransportENH, time.Second, 100 * time.Millisecond, 120 * time.Millisecond, time.Second, time.Second},
		{"ens: no scan timeout", TransportENS, 0, 100 * time.Millisecond, 120 * time.Millisecond, 100 * time.Millisecond, 120 * time.Millisecond},
		{"udp: scan over transport deadlines", TransportUDPPlain, time.Second, 100 * time.Millisecond, 120 * time.Millisecond, time.Second, time.Second},
		{"tcp: scan over transport deadlines", TransportTCPPlain, time.Second, 100 * time.Millisecond, 120 * time.Millisecond, time.Second, time.Second},
		{"direct stays unchanged", TransportAdapterDirect, time.Second, 0, 120 * time.Millisecond, 0, 120 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := TransportConfig{Protocol: tc.protocol, ReadTimeout: tc.read, WriteTimeout: tc.write}
			got := clampEbusdTCPTimeouts(cfg, tc.scan)
			if got.ReadTimeout != tc.wantR || got.WriteTimeout != tc.wantW {
				t.Fatalf("timeouts = (%s, %s), want (%s, %s)", got.ReadTimeout, got.WriteTimeout, tc.wantR, tc.wantW)
			}
		})
	}
}

func TestOpenTransportAppliesScanTimeoutAfterNormalization(t *testing.T) {
	const scanTimeout = 2 * time.Second
	conn := &openTransportConn{}
	conn.read.WriteByte(0x42)
	tr, closeFn, err := OpenTransport(context.Background(), Config{
		ScanRequestTimeout: scanTimeout,
		TransportConfig: TransportConfig{
			Address:      "tcp-plain://127.0.0.1:19001",
			ReadTimeout:  time.Millisecond,
			WriteTimeout: time.Millisecond,
			Dial:         func(context.Context, string, string, time.Duration) (net.Conn, error) { return conn, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeFn() })
	start := time.Now()
	if _, err := tr.ReadByte(); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Write([]byte{0x42}); err != nil {
		t.Fatal(err)
	}
	end := time.Now()
	for name, deadline := range map[string]time.Time{"read": conn.readDeadline, "write": conn.writeDeadline} {
		if deadline.Before(start.Add(scanTimeout)) || deadline.After(end.Add(scanTimeout)) {
			t.Errorf("%s deadline = %s after start, want %s", name, deadline.Sub(start), scanTimeout)
		}
	}
}

func checkOpenTransportError(t *testing.T, tr transport.RawTransport, closeFn func() error, err error, want string, cause error) {
	t.Helper()
	if tr != nil || closeFn != nil || err == nil || err.Error() != want || !errors.Is(err, cause) {
		t.Fatalf("OpenTransport = (%v, %v, %v), want (nil, nil, %q) wrapping %v", tr, closeFn != nil, err, want, cause)
	}
}

func TestOpenTransportWithENHConnWrapperPipe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply transport.ENHCommand
	}{
		{"success", transport.ENHResResetted},
		{"failed initialization", transport.ENHResErrorHost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, peer := net.Pipe()
			defer func() { _ = conn.Close() }()
			defer func() { _ = peer.Close() }()
			if err := peer.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			peerResult := make(chan error, 1)
			go func() { peerResult <- exchangeOpenTransportInit(peer, transport.EncodeENH(tc.reply, 1)) }()

			const dialTimeout = time.Second
			const scanTimeout = 2 * time.Second
			const writeTimeout = 3 * time.Second
			const address = "127.0.0.1:19001"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var dials, wraps int
			wrapped := &openTransportWrapper{Conn: conn}
			cfg := Config{ScanRequestTimeout: scanTimeout, TransportConfig: TransportConfig{
				Address:      "enh://" + address,
				DialTimeout:  dialTimeout,
				ReadTimeout:  time.Millisecond,
				WriteTimeout: writeTimeout,
				Dial: func(gotCtx context.Context, network, gotAddress string, timeout time.Duration) (net.Conn, error) {
					dials++
					if gotCtx != ctx || network != "tcp" || gotAddress != address || timeout != dialTimeout {
						t.Fatalf("dial received (%v, %q, %q, %v)", gotCtx, network, gotAddress, timeout)
					}
					return conn, nil
				},
			}}
			start := time.Now()
			tr, closeFn, err := OpenTransportWithENHConnWrapper(ctx, cfg, func(got net.Conn) net.Conn {
				wraps++
				if got != conn || dials != 1 {
					t.Fatalf("wrapper received %v after %d dials, want the established connection after one dial", got, dials)
				}
				return wrapped
			})
			end := time.Now()
			if peerErr := <-peerResult; peerErr != nil {
				t.Fatal(peerErr)
			}
			if dials != 1 || wraps != 1 || wrapped.writes != 1 {
				t.Fatalf("got %d dials, %d wraps and %d writes through wrapper, want one each", dials, wraps, wrapped.writes)
			}
			for _, deadline := range []struct {
				name string
				got  time.Time
				want time.Duration
			}{
				{"read", wrapped.readDeadline, scanTimeout},
				{"write", wrapped.writeDeadline, writeTimeout},
			} {
				if deadline.got.Before(start.Add(deadline.want)) || deadline.got.After(end.Add(deadline.want)) {
					t.Errorf("%s deadline = %s after start, want %s from the time of the operation", deadline.name, deadline.got.Sub(start), deadline.want)
				}
			}
			if tc.reply == transport.ENHResErrorHost {
				checkOpenTransportError(t, tr, closeFn, err, "gateway transport init failed: enh init host error 0x01: "+ebuserrors.ErrAdapterHostError.Error(), ebuserrors.ErrAdapterHostError)
				var failure *HandshakeFailure
				if !errors.As(err, &failure) || failure.Outcome.Attempts != 1 || !reflect.DeepEqual(failure.Outcome.Payloads, []string{"adapter_host_error"}) {
					t.Fatalf("expected one failed INIT attempt with an adapter host error, got %v", err)
				}
			} else {
				if _, ok := tr.(*transport.ENHTransport); !ok || closeFn == nil || err != nil || wrapped.closes != 0 {
					t.Fatalf("open = (%T, %t, %v), wrapper closes = %d", tr, closeFn != nil, err, wrapped.closes)
				}
				if err := closeFn(); err != nil {
					t.Fatal(err)
				}
				if _, err := tr.Write([]byte{0}); !errors.Is(err, ebuserrors.ErrTransportClosed) {
					t.Fatalf("write after returned close = %v, want ErrTransportClosed", err)
				}
			}
			if wrapped.closes != 1 {
				t.Fatalf("wrapper closed %d times, want one", wrapped.closes)
			}
			if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("peer read after close = %v, want EOF", err)
			}
		})
	}
}

func TestOpenTransportWithENHConnWrapperCanceledDial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dials := 0
	cfg := Config{TransportConfig: TransportConfig{Dial: func(gotCtx context.Context, _, _ string, _ time.Duration) (net.Conn, error) {
		dials++
		if gotCtx != ctx || gotCtx.Err() != context.Canceled {
			t.Fatalf("dial received %v, want the canceled caller context", gotCtx)
		}
		return nil, gotCtx.Err()
	}}}
	tr, closeFn, err := OpenTransportWithENHConnWrapper(ctx, cfg, unexpectedOpenTransportWrapper(t))
	checkOpenTransportError(t, tr, closeFn, err, "gateway transport dial failed: context canceled", context.Canceled)
	if dials != 1 || OpenFailureClass(err) != "canceled" {
		t.Fatalf("dials = %d, class = %q, want one dial and canceled", dials, OpenFailureClass(err))
	}
}

func TestOpenTransportWithENHConnWrapperBypass(t *testing.T) {
	for _, tc := range []openTransportEndpoint{
		{"ENS overrides ENH over TCP", TransportConfig{Protocol: TransportENH, Address: " ENS://127.0.0.1:19002 "}, TransportENH, "tcp", "127.0.0.1:19002"},
		{"ENS over Unix", TransportConfig{Address: "ens:///var/run/ebusd/ebusd.socket"}, TransportENH, "unix", "/var/run/ebusd/ebusd.socket"},
		{"explicit ENS", TransportConfig{Protocol: TransportENS, Address: "127.0.0.1:19002", Network: "tcp"}, TransportENS, "tcp", "127.0.0.1:19002"},
		{"UDP plain", TransportConfig{Address: "udp-plain://127.0.0.1:19001"}, TransportUDPPlain, "udp", "127.0.0.1:19001"},
		{"TCP plain overrides ENH", TransportConfig{Protocol: TransportENH, Address: "tcp-plain://127.0.0.1:19001"}, TransportTCPPlain, "tcp", "127.0.0.1:19001"},
		{"ebusd TCP", TransportConfig{Address: "ebusd-tcp://127.0.0.1:19001"}, TransportEbusdTCP, "tcp", "127.0.0.1:19001"},
		{"direct adapter", TransportConfig{Address: "adapter-direct://127.0.0.1:19001"}, TransportAdapterDirect, "tcp", "127.0.0.1:19001"},
		{"serial adapter", TransportConfig{Address: "enh:" + testSerialDevice}, TransportAdapterDirect, TransportNetworkSerial, testSerialDevice},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkOpenTransportEndpointUsing(t, tc, func(ctx context.Context, cfg Config) (transport.RawTransport, func() error, error) {
				return OpenTransportWithENHConnWrapper(ctx, cfg, unexpectedOpenTransportWrapper(t))
			})
		})
	}
}

func unexpectedOpenTransportWrapper(t *testing.T) func(net.Conn) net.Conn {
	t.Helper()
	return func(net.Conn) net.Conn {
		t.Fatal("unexpected connection wrapper call")
		return nil
	}
}

func exchangeOpenTransportInit(peer net.Conn, reply [2]byte) error {
	var request [2]byte
	if _, err := io.ReadFull(peer, request[:]); err != nil {
		return err
	}
	if want := transport.EncodeENH(transport.ENHReqInit, 1); request != want {
		return fmt.Errorf("INIT request = %x, want %x", request, want)
	}
	_, err := peer.Write(reply[:])
	return err
}

type openTransportWrapper struct {
	net.Conn
	readDeadline, writeDeadline time.Time
	writes, closes              int
}

func (c *openTransportWrapper) Write(p []byte) (int, error) {
	c.writes++
	return c.Conn.Write(p)
}

func (c *openTransportWrapper) SetReadDeadline(deadline time.Time) error {
	c.readDeadline = deadline
	return c.Conn.SetReadDeadline(deadline)
}

func (c *openTransportWrapper) SetWriteDeadline(deadline time.Time) error {
	c.writeDeadline = deadline
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *openTransportWrapper) Close() error {
	c.closes++
	return c.Conn.Close()
}

type openTransportConn struct {
	net.Conn
	read, written               bytes.Buffer
	readDeadline, writeDeadline time.Time
	shortWrite                  bool
	closeErr                    error
	closes                      int
}

func (c *openTransportConn) Read(p []byte) (int, error) { return c.read.Read(p) }
func (c *openTransportConn) Write(p []byte) (int, error) {
	if c.shortWrite {
		return 0, nil
	}
	return c.written.Write(p)
}
func (c *openTransportConn) SetReadDeadline(deadline time.Time) error {
	c.readDeadline = deadline
	return nil
}
func (c *openTransportConn) SetWriteDeadline(deadline time.Time) error {
	c.writeDeadline = deadline
	return nil
}
func (c *openTransportConn) Close() error {
	c.closes++
	return c.closeErr
}

type openTransportPreset struct {
	transport.RawTransport
	features          []byte
	initErr, closeErr error
	closes            int
}

func (t *openTransportPreset) Init(features byte) (byte, error) {
	t.features = append(t.features, features)
	return features, t.initErr
}

func (t *openTransportPreset) Close() error {
	t.closes++
	return t.closeErr
}
