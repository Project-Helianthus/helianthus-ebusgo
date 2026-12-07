//go:build linux || darwin

package adaptermux

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/ptytest"
	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestOpenAdapterDirectSerialForms(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "")
	for _, test := range []struct {
		name     string
		prefix   string
		protocol string
		network  string
		baud     uint32
	}{
		{"add-on ens uri", "adapter-direct-ens://", "adapter-direct", "tcp", 115200},
		{"add-on enh uri", "adapter-direct://", "adapter-direct", "tcp", 9600},
		{"ens path-only", "ens:", "", "", 115200},
		{"enh path-only", "enh:", "", "", 9600},
		{"bare path and transport flag", "", "ens", "unix", 115200},
	} {
		t.Run(test.name, func(t *testing.T) {
			pair := ptytest.Open(t)
			adapter := ptytest.ServeAdapter(pair)
			settings := AdapterDirectSettings{
				Protocol: test.protocol, Network: test.network, Address: test.prefix + pair.DevicePath,
			}
			active, mux, closeTransport, err := OpenAdapterDirect(context.Background(), &settings)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { closeOrLog(t, active, "active transport") })
			t.Cleanup(func() {
				if err := closeTransport(); err != nil {
					t.Error(err)
				}
			})
			adapter.WaitInit(t, 10*time.Second)
			if got := pair.Baud(t); got != test.baud {
				t.Fatalf("speed = %d, want %d", got, test.baud)
			}
			if settings.Network != NetworkSerial || settings.Address != pair.DevicePath {
				t.Fatalf("normalized tuple %q %q", settings.Network, settings.Address)
			}
			if mux.cfg.IdleReleaseGrace != 200*time.Millisecond || mux.cfg.MaxOwnershipDuration != 10*time.Second ||
				mux.cfg.ReadTimeout != 50*time.Millisecond || mux.cfg.DialTimeout != 5*time.Second || mux.cfg.WriteTimeout != 5*time.Second {
				t.Fatalf("default timing = %+v", mux.cfg)
			}
			if mux.cfg.IsKnownInitiatorByte(0x71) || !mux.cfg.IsKnownInitiatorByte(0x72) {
				t.Fatal("default phantom filter did not reject only its configured byte")
			}
			if mux.V8Classifier() != nil || mux.proxyListener.Load() != nil || settings.PassiveTransport != nil {
				t.Fatal("unset options enabled the classifier, proxy or passive transport")
			}
		})
	}
}

func TestOpenAdapterDirectCloseStopsMuxAndProxy(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "shadow")
	pair := ptytest.Open(t)
	ptytest.ServeAdapter(pair)
	timing := AdapterMuxTiming{80 * time.Millisecond, 3 * time.Second, 70 * time.Millisecond}
	reject := " 0x72, , 0X73, 74 "
	memory := NewAdapterStepMemory()
	lost := make(chan string, 2)
	settings := AdapterDirectSettings{
		Address: "enh:" + pair.DevicePath, DialTimeout: 2 * time.Second, WriteTimeout: 3 * time.Second,
		Timing: &timing, ProxyListenAddr: "127.0.0.1:0", PhantomInitiatorRejectBytes: &reject,
		BroadcastListen: true, AdapterStepMemory: memory, BlackholeThreshold: 9 * time.Second,
		OnConnectionLost: func(reason string) { lost <- reason },
	}
	active, mux, closeTransport, err := OpenAdapterDirect(context.Background(), &settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeTransport(); err != nil {
			t.Error(err)
		}
	})

	if active.(*activeTransport).mux != mux || mux.stepMemory != memory {
		t.Fatal("active transport, classifier and shared step memory do not belong to one generation")
	}
	if mux.cfg.IdleReleaseGrace != 80*time.Millisecond || mux.cfg.MaxOwnershipDuration != 3*time.Second ||
		mux.cfg.ReadTimeout != 70*time.Millisecond || mux.cfg.DialTimeout != 2*time.Second ||
		mux.cfg.WriteTimeout != 3*time.Second || mux.cfg.BlackholeThreshold != 9*time.Second {
		t.Fatalf("configured timing = %+v", mux.cfg)
	}
	reject = ""
	if known := mux.cfg.IsKnownInitiatorByte; known(0x72) || known(0x73) || known(0x74) || !known(0x71) {
		t.Fatal("custom phantom filter did not retain the configured bytes")
	}
	if mux.V8Classifier().Mode() != v8classifier.ModeShadow {
		t.Fatal("shadow classifier did not start")
	}
	if event, err := settings.PassiveTransport.(transport.StreamEventReader).ReadEvent(); err != nil || event.Kind != transport.StreamEventReset {
		t.Fatalf("passive transport missed initial reset: %+v, %v", event, err)
	}

	proxy := mux.proxyListener.Load()
	if proxy == nil || !proxy.Ready() {
		t.Fatal("proxy listener did not start")
	}
	client, err := net.DialTimeout("tcp", proxy.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	init := transport.EncodeENH(transport.ENHReqInit, 1)
	if _, err := client.Write(init[:]); err != nil {
		t.Fatal(err)
	}
	var reply [2]byte
	if _, err := io.ReadFull(client, reply[:]); err != nil {
		t.Fatalf("proxy session did not finish INIT: %v", err)
	}
	if want := transport.EncodeENH(transport.ENHResResetted, 1); reply != want {
		t.Fatalf("proxy INIT response = %x, want %x", reply, want)
	}

	if err := closeTransport(); err != nil {
		t.Fatal(err)
	}
	if proxy.Ready() || proxy.ctx.Err() == nil || mux.ctx.Err() == nil || mux.conn != nil {
		t.Fatal("close did not stop the proxy and mux")
	}
	if _, err := client.Read(reply[:]); !errors.Is(err, io.EOF) {
		t.Fatalf("accepted proxy session read after close: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", proxy.Addr().String(), 2*time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("proxy still accepts after close")
	}
	select {
	case <-settings.PassiveTransport.(*passiveTransport).done:
	default:
		t.Fatal("passive transport remained open")
	}
	joined := make(chan struct{})
	go func() {
		proxy.wg.Wait()
		mux.wg.Wait()
		close(joined)
	}()
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy or mux goroutine still running after close")
	}
	select {
	case reason := <-lost:
		t.Fatalf("normal close reported terminal loss: %s", reason)
	default:
	}
	if err := closeTransport(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

func TestOpenAdapterDirectRejectsInvalidSettingsBeforeDial(t *testing.T) {
	validTiming := AdapterMuxTiming{200 * time.Millisecond, 10 * time.Second, 50 * time.Millisecond}
	badPhantom := "100"
	for _, test := range []struct {
		name     string
		settings AdapterDirectSettings
		env      string
		want     string
	}{
		{"idle", AdapterDirectSettings{Timing: &AdapterMuxTiming{-time.Second, validTiming.MaxOwnershipDuration, validTiming.ReadTimeout}}, "", "adapter mux timing durations must be positive"},
		{"ownership", AdapterDirectSettings{Timing: &AdapterMuxTiming{validTiming.IdleReleaseGrace, -time.Second, validTiming.ReadTimeout}}, "", "adapter mux timing durations must be positive"},
		{"read", AdapterDirectSettings{Timing: &AdapterMuxTiming{validTiming.IdleReleaseGrace, validTiming.MaxOwnershipDuration, 0}}, "", "adapter mux timing durations must be positive"},
		{"phantom", AdapterDirectSettings{PhantomInitiatorRejectBytes: &badPhantom}, "", `invalid -phantom-initiator-reject-bytes "100": invalid hex byte "100"`},
		{"classifier", AdapterDirectSettings{}, "invalid", "expected off|shadow|enforce"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(v8classifier.EnvVarName, test.env)
			test.settings.Protocol = "ens"
			test.settings.Network = NetworkSerial
			test.settings.Address = filepath.Join(t.TempDir(), "absent")
			_, _, _, err := OpenAdapterDirect(context.Background(), &test.settings)
			var rejected *AdapterDirectConfigError
			if !errors.As(err, &rejected) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("open error = %v, want configuration rejection containing %q", err, test.want)
			}
		})
	}
}

func TestOpenAdapterDirectAbsentSerialDeviceIsAnOpenFailure(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "")
	disabled := ""
	settings := AdapterDirectSettings{
		Protocol: "ens", Network: NetworkSerial, Address: filepath.Join(t.TempDir(), "absent"),
		PhantomInitiatorRejectBytes: &disabled,
	}
	_, _, _, err := OpenAdapterDirect(context.Background(), &settings)
	var rejected *AdapterDirectConfigError
	if err == nil || errors.As(err, &rejected) || !strings.HasPrefix(err.Error(), "start multiplexer: ") {
		t.Fatalf("open error = %v, want mux startup failure", err)
	}
}
