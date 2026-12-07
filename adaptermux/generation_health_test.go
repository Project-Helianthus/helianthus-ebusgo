package adaptermux

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestAdapterDirectBlackholeReportsLoss(t *testing.T) {
	const threshold = 40 * time.Millisecond
	for _, hadTraffic := range []bool{false, true} {
		name := "silent bus"
		if hadTraffic {
			name = "traffic then blackhole"
		}
		t.Run(name, func(t *testing.T) {
			addr, upstream := serveGenerationAdapter(t)
			settings := AdapterDirectSettings{
				Protocol: "adapter-direct", Address: addr,
				Timing:             &AdapterMuxTiming{200 * time.Millisecond, 10 * time.Second, 5 * time.Millisecond},
				BlackholeThreshold: threshold,
			}
			mux, _ := openGenerationForTest(t, &settings)
			if !hadTraffic {
				select {
				case trigger := <-mux.Lost():
					t.Fatalf("silent bus reported loss: %q", trigger)
				case <-time.After(4 * threshold):
				}
				if !mux.ManagedConnectionReady() {
					t.Fatal("silent bus lost its managed connection")
				}
				return
			}

			frame := transport.EncodeENH(transport.ENHResReceived, 0x42)
			if _, err := upstream().Write(frame[:]); err != nil {
				t.Fatal(err)
			}
			requireGenerationLoss(t, mux, transport.LossTriggerAdapterConnectionLost)
			if mux.ManagedConnectionReady() {
				t.Fatal("blackholed connection still reports ready")
			}
		})
	}
}

func TestFatalProxyAcceptRetiresSessionsBeforeLoss(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		name := "listener loss"
		if concurrent {
			name = "upstream loss during retirement"
		}
		t.Run(name, func(t *testing.T) {
			addr, upstream := serveGenerationAdapter(t)
			callback := make(chan string, 2)
			settings := AdapterDirectSettings{
				Protocol: "adapter-direct", Address: addr, ProxyListenAddr: "127.0.0.1:0",
				OnConnectionLost: func(reason string) { callback <- reason },
			}
			mux, closeTransport := openGenerationForTest(t, &settings)
			release := make(chan struct{})
			releaseSessions := sync.OnceFunc(func() { close(release) })
			defer releaseSessions()
			var clients []net.Conn
			var sessionsClosing []<-chan struct{}
			for range 2 {
				server, client := net.Pipe()
				t.Cleanup(func() { _ = client.Close() })
				conn := &generationRetirementConn{Conn: server, closing: make(chan struct{}), release: release}
				if mux.AddSession(conn) == 0 {
					t.Fatal("live generation rejected proxy session")
				}
				clients = append(clients, client)
				sessionsClosing = append(sessionsClosing, conn.closing)
			}
			proxy := mux.proxyListener.Load()
			if !mux.ProxyReady() {
				t.Fatal("bound proxy was never ready")
			}
			if err := proxy.listener.Close(); err != nil {
				t.Fatal(err)
			}
			for _, closing := range sessionsClosing {
				select {
				case <-closing:
				case <-time.After(time.Second):
					t.Fatal("fatal Accept did not start retiring every session")
				}
			}
			if mux.ProxyReady() {
				t.Fatal("failed listener still reported ready")
			}
			if concurrent {
				if err := upstream().Close(); err != nil {
					t.Fatal(err)
				}
				select {
				case event := <-mux.activeCh:
					if !errors.Is(event.err, ebuserrors.ErrAdapterReset) {
						t.Fatalf("upstream disconnect produced %+v, want adapter reset", event)
					}
				case <-time.After(time.Second):
					t.Fatal("upstream teardown did not reach the loss callback")
				}
				// The reset arrives while reconnect holds the use gate. Reacquire
				// it to prove the upstream callback returned during retirement.
				returned := make(chan struct{})
				go func() {
					mux.connectionUseMu.Lock()
					mux.connectionUseMu.Unlock()
					close(returned)
				}()
				select {
				case <-returned:
				case <-time.After(time.Second):
					t.Fatal("upstream callback blocked behind proxy retirement")
				}
				select {
				case trigger := <-mux.Lost():
					t.Fatalf("loss published before session retirement: %q", trigger)
				default:
				}
			}
			select {
			case trigger := <-callback:
				t.Fatalf("callback published before session retirement: %q", trigger)
			default:
			}
			releaseSessions()
			select {
			case trigger := <-callback:
				if trigger != "proxy_listener_failed" {
					t.Fatalf("callback loss = %q", trigger)
				}
			case <-time.After(time.Second):
				t.Fatal("no fatal Accept callback after session retirement")
			}
			// In the listener-only case, the first Lost call comes after publication.
			requireGenerationLoss(t, mux, transport.LossTriggerProxyListenerFailed)
			for _, client := range clients {
				_ = client.SetReadDeadline(time.Now().Add(time.Second))
				var buf [1]byte
				if n, err := client.Read(buf[:]); n != 0 || !errors.Is(err, io.EOF) {
					t.Errorf("retired proxy client read = %d, %v, want EOF", n, err)
				}
			}
			if err := closeTransport(); err != nil {
				t.Fatal(err)
			}
			select {
			case trigger := <-callback:
				t.Fatalf("duplicate loss callback: %q", trigger)
			default:
			}
		})
	}
}

type generationRetirementConn struct {
	net.Conn
	closing chan struct{}
	release <-chan struct{}
}

func (conn *generationRetirementConn) Close() error {
	close(conn.closing)
	<-conn.release
	return conn.Conn.Close()
}

func TestAdapterDirectProxyReadiness(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "")
	t.Run("dial failure", func(t *testing.T) {
		unused := listenForGenerationTest(t)
		if err := unused.Close(); err != nil {
			t.Fatal(err)
		}
		settings := AdapterDirectSettings{Protocol: "adapter-direct", Address: unused.Addr().String(), ProxyListenAddr: "127.0.0.1:0"}
		active, mux, closer, err := OpenAdapterDirect(context.Background(), &settings)
		if err == nil || !strings.HasPrefix(err.Error(), "start multiplexer: ") || active != nil || mux != nil || closer != nil || mux.ProxyReady() {
			t.Fatalf("dial failure returned a generation or the wrong error: %v", err)
		}
	})
	t.Run("bind failure", func(t *testing.T) {
		addr, _ := serveGenerationAdapter(t)
		occupied := listenForGenerationTest(t)
		settings := AdapterDirectSettings{Protocol: "adapter-direct", Address: addr, ProxyListenAddr: occupied.Addr().String()}
		active, mux, closer, err := OpenAdapterDirect(context.Background(), &settings)
		if err == nil || !strings.HasPrefix(err.Error(), "proxy listener: ") || active != nil || mux != nil || closer != nil || mux.ProxyReady() {
			t.Fatalf("bind failure returned a generation or the wrong error: %v", err)
		}
	})
	t.Run("no proxy configured", func(t *testing.T) {
		addr, _ := serveGenerationAdapter(t)
		settings := AdapterDirectSettings{Protocol: "adapter-direct", Address: addr}
		mux, _ := openGenerationForTest(t, &settings)
		if !mux.ManagedConnectionReady() || mux.ProxyReady() {
			t.Fatal("ready connection without a bound listener reported proxy readiness")
		}
	})
	t.Run("withdrawal and replacement", func(t *testing.T) {
		addr, _ := serveGenerationAdapter(t)
		settings := AdapterDirectSettings{Protocol: "adapter-direct", Address: addr, ProxyListenAddr: "127.0.0.1:0"}
		first, closeFirst := openGenerationForTest(t, &settings)
		if !first.ProxyReady() {
			t.Fatal("first bound listener was not ready")
		}
		fenced := make(chan struct{})
		first.connectionUseMu.Lock()
		go func() {
			first.Fence()
			close(fenced)
		}()
		select {
		case <-fenced:
			first.connectionUseMu.Unlock()
		case <-time.After(time.Second):
			first.connectionUseMu.Unlock()
			t.Fatal("Fence waited for the managed connection gate")
		}
		if first.ProxyReady() || !first.connectionLossDelegated.Load() || first.ctx.Err() == nil || first.proxyListener.Load().ctx.Err() == nil {
			t.Fatal("Fence did not withdraw admission and cancel the mux and listener")
		}
		if err := closeFirst(); err != nil {
			t.Fatal(err)
		}
		select {
		case trigger := <-first.Lost():
			t.Fatalf("normal withdrawal reported loss: %q", trigger)
		default:
		}

		settings.Address, _ = serveGenerationAdapter(t)
		second, _ := openGenerationForTest(t, &settings)
		if first.ProxyReady() || !second.ProxyReady() || first.Lost() == second.Lost() {
			t.Fatal("replacement did not get independent readiness and loss state")
		}
		second.FenceManagedConnection()
		if second.ProxyReady() || !second.proxyListener.Load().Ready() {
			t.Fatal("a bound listener retained proxy readiness at the mux fence")
		}
		select {
		case trigger := <-second.Lost():
			t.Fatalf("mux fence reported loss: %q", trigger)
		default:
		}
	})
}

func openGenerationForTest(t *testing.T, settings *AdapterDirectSettings) (*Mux, func() error) {
	t.Helper()
	t.Setenv(v8classifier.EnvVarName, "")
	_, mux, closer, err := OpenAdapterDirect(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closer(); err != nil {
			t.Error(err)
		}
	})
	return mux, closer
}

func requireGenerationLoss(t *testing.T, mux *Mux, want transport.LossTrigger) {
	t.Helper()
	lost := mux.Lost()
	select {
	case trigger, ok := <-lost:
		if !ok || trigger != want {
			t.Fatalf("loss = %q, open = %v, want %q", trigger, ok, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("no terminal loss, want %q", want)
	}
	select {
	case duplicate, ok := <-lost:
		if ok {
			t.Fatalf("duplicate loss: %q", duplicate)
		}
	case <-time.After(time.Second):
		t.Fatal("loss channel did not close")
	}
}

func listenForGenerationTest(t *testing.T) *net.TCPListener {
	t.Helper()
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

// serveGenerationAdapter answers the opener's INIT and INFO, then leaves the
// connection idle until the test injects traffic or closes it.
func serveGenerationAdapter(t *testing.T) (string, func() net.Conn) {
	t.Helper()
	listener := listenForGenerationTest(t)
	setup := make(chan struct{})
	var conn net.Conn
	var setupErr error
	go func() {
		defer close(setup)
		conn, setupErr = listener.Accept()
		if setupErr != nil {
			return
		}
		if setupErr = conn.SetDeadline(time.Now().Add(5 * time.Second)); setupErr != nil {
			return
		}
		for _, reply := range [][2]byte{
			transport.EncodeENH(transport.ENHResResetted, 1),
			transport.EncodeENH(transport.ENHResInfo, 0),
		} {
			var request [2]byte
			if _, setupErr = io.ReadFull(conn, request[:]); setupErr != nil {
				return
			}
			if _, setupErr = conn.Write(reply[:]); setupErr != nil {
				return
			}
		}
		setupErr = conn.SetDeadline(time.Time{})
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-setup
		if conn != nil {
			_ = conn.Close()
		}
	})
	return listener.Addr().String(), func() net.Conn {
		t.Helper()
		<-setup
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		return conn
	}
}
