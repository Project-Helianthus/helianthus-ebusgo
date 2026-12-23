//go:build unix

package engine

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"golang.org/x/sys/unix"
)

func TestOpenTransportWithENHConnWrapperLoopback(t *testing.T) {
	for _, mode := range []string{"default dialer without wrapper", "default dialer with wrapper", "supplied TCP dialer with wrapper"} {
		t.Run(mode, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			deadline := time.Now().Add(5 * time.Second)
			if err := listener.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			peerResult := make(chan error, 1)
			go func() {
				peer, acceptErr := listener.AcceptTCP()
				if acceptErr != nil {
					peerResult <- acceptErr
					return
				}
				defer func() { _ = peer.Close() }()
				if err := peer.SetDeadline(deadline); err != nil {
					peerResult <- err
					return
				}
				peerResult <- exchangeOpenTransportInit(peer, transport.EncodeENH(transport.ENHResResetted, 1))
			}()

			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			cfg := Config{TransportConfig: TransportConfig{
				Address:      "enh://" + listener.Addr().String(),
				DialTimeout:  time.Second,
				ReadTimeout:  time.Second,
				WriteTimeout: time.Second,
			}}
			var supplied *net.TCPConn
			dials := 0
			if mode == "supplied TCP dialer with wrapper" {
				cfg.TransportConfig.Dial = func(ctx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
					dials++
					dialer := net.Dialer{Timeout: timeout}
					conn, err := dialer.DialContext(ctx, network, address)
					if err != nil {
						return nil, err
					}
					supplied = conn.(*net.TCPConn)
					// Clear Go's default so the test observes the engine's TCP setup.
					if err := supplied.SetNoDelay(false); err != nil {
						_ = supplied.Close()
						return nil, err
					}
					checkOpenTransportTCPNoDelay(t, supplied, false)
					return supplied, nil
				}
			}

			var closeFn func() error
			if mode == "default dialer without wrapper" {
				_, closeFn, err = OpenTransport(ctx, cfg)
			} else {
				wrapped := &openTransportWrapper{}
				wraps := 0
				_, closeFn, err = OpenTransportWithENHConnWrapper(ctx, cfg, func(conn net.Conn) net.Conn {
					wraps++
					wrapped.Conn = conn
					tcpConn, ok := conn.(*net.TCPConn)
					if !ok || conn.RemoteAddr().String() != listener.Addr().String() {
						t.Errorf("wrapper received %T connected to %v, want TCP to loopback listener", conn, conn.RemoteAddr())
						return wrapped
					}
					if supplied != nil && tcpConn != supplied {
						t.Error("wrapper did not receive the supplied TCP connection")
					}
					checkOpenTransportTCPNoDelay(t, tcpConn, true)
					return wrapped
				})
				if wraps != 1 || wrapped.writes != 1 {
					t.Errorf("got %d wraps and %d writes through wrapper, want one each", wraps, wrapped.writes)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := closeFn(); err != nil {
				t.Fatal(err)
			}
			if err := <-peerResult; err != nil {
				t.Fatal(err)
			}
			if mode == "supplied TCP dialer with wrapper" && dials != 1 {
				t.Errorf("supplied dialer called %d times, want one", dials)
			}
		})
	}
}

func checkOpenTransportTCPNoDelay(t *testing.T, conn *net.TCPConn, enabled bool) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Error(err)
		return
	}
	var value int
	var socketErr error
	if err := raw.Control(func(fd uintptr) {
		value, socketErr = unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NODELAY)
	}); err != nil {
		t.Error(err)
		return
	}
	if socketErr != nil || (value != 0) != enabled {
		t.Errorf("TCP_NODELAY = %d, err = %v, want enabled = %t and nil error", value, socketErr, enabled)
	}
}
