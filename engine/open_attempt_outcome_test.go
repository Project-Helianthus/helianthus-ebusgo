package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestRejectedSettingsFailBeforeAnyDial(t *testing.T) {
	const address = "adapter.invalid:9999"
	for _, tc := range []struct {
		name   string
		config TransportConfig
		want   string
	}{
		{"unsupported protocol", TransportConfig{Protocol: "enh-unsupported", Network: "tcp", Address: address},
			`gateway transport unsupported protocol "enh-unsupported"`},
		{"UDP on TCP", TransportConfig{Protocol: TransportUDPPlain, Network: "tcp", Address: address},
			`gateway transport "udp-plain" requires a udp network`},
		{"blank network", TransportConfig{Protocol: TransportENH, Network: " ", Address: address},
			"gateway transport missing network"},
		{"blank address", TransportConfig{Protocol: TransportENH, Network: "tcp", Address: " "},
			"gateway transport missing address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dials := 0
			tc.config.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
				dials++
				return nil, errors.New("unexpected dial")
			}
			tr, closeFn, err := OpenTransport(context.Background(), Config{TransportConfig: tc.config})
			checkOpenTransportError(t, tr, closeFn, err, tc.want+": "+ebuserrors.ErrInvalidPayload.Error(), ebuserrors.ErrInvalidPayload)
			if dials != 0 || OpenFailureClass(err) != "config_rejected" || HandshakeText(err) != "" {
				t.Fatalf("dials = %d, class = %q, handshake = %q; want zero dials, config_rejected, no handshake", dials, OpenFailureClass(err), HandshakeText(err))
			}
		})
	}
}

func TestValidateTransportSettingsMatchesOpenTransport(t *testing.T) {
	const address = "adapter.invalid:9999"
	for _, tc := range []struct {
		name   string
		config TransportConfig
		valid  bool
	}{
		{"enh", TransportConfig{Protocol: TransportENH, Network: "tcp", Address: address}, true},
		{"default protocol", TransportConfig{Network: "tcp", Address: address}, true},
		{"ens", TransportConfig{Protocol: TransportENS, Network: "tcp", Address: address}, true},
		{"enh uri", TransportConfig{Address: "enh://" + address}, true},
		{"tcp-plain", TransportConfig{Protocol: TransportTCPPlain, Network: "tcp", Address: address}, true},
		{"ebusd alias", TransportConfig{Protocol: "ebusd", Network: "tcp", Address: address}, true},
		{"udp-plain", TransportConfig{Protocol: TransportUDPPlain, Network: "udp", Address: address}, true},
		{"udp4", TransportConfig{Protocol: TransportUDPPlain, Network: "udp4", Address: address}, true},
		{"udp6", TransportConfig{Protocol: TransportUDPPlain, Network: "udp6", Address: address}, true},
		{"unknown scheme", TransportConfig{Address: "unsupported://" + address}, false},
		{"uri without port", TransportConfig{Address: "tcp-plain://adapter.invalid"}, false},
		{"default network", TransportConfig{Protocol: TransportENH, Address: address}, true},
		{"default address", TransportConfig{Protocol: TransportENH, Network: "tcp"}, true},
		{"unknown protocol", TransportConfig{Protocol: "enh-unsupported", Network: "tcp", Address: address}, false},
		{"udp-plain over tcp", TransportConfig{Protocol: TransportUDPPlain, Network: "tcp", Address: address}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{TransportConfig: tc.config}
			normalized, verdict := ValidateTransportSettings(cfg)
			if tc.valid != (verdict == nil) {
				t.Fatalf("validation = %v; want valid=%t", verdict, tc.valid)
			}
			dials := 0
			cfg.TransportConfig.Dial = func(_ context.Context, network, address string, _ time.Duration) (net.Conn, error) {
				dials++
				if network != normalized.Network || address != normalized.Address {
					t.Fatalf("dial endpoint = %q/%q; validated %q/%q", network, address, normalized.Network, normalized.Address)
				}
				if normalized.Protocol == TransportUDPPlain {
					return &net.UDPConn{}, nil
				}
				conn := &openTransportConn{}
				response := transport.EncodeENH(transport.ENHResResetted, 1)
				conn.read.Write(response[:])
				return conn, nil
			}
			tr, closeFn, openErr := OpenTransport(context.Background(), cfg)
			if tc.valid {
				if tr == nil || closeFn == nil || openErr != nil || dials != 1 {
					t.Fatalf("open = (%T, %t, %v), dials = %d; want one dial and an open transport", tr, closeFn != nil, openErr, dials)
				}
				_ = closeFn()
				return
			}
			checkOpenTransportError(t, tr, closeFn, openErr, verdict.Error(), ebuserrors.ErrInvalidPayload)
			if dials != 0 || !IsRejectedConfig(verdict) || !IsRejectedConfig(openErr) {
				t.Fatalf("dials = %d, validation = %v, open = %v; want no dial and both errors classified as rejections", dials, verdict, openErr)
			}
		})
	}
	injected := Config{Transport: transport.NewLoopback(), TransportConfig: TransportConfig{Address: "invalid://ignored"}}
	got, err := ValidateTransportSettings(injected)
	if got.Address != injected.TransportConfig.Address || got.Network != "" || got.Protocol != "" || err != nil {
		t.Fatalf("injected transport validation = %+v, %v; want unchanged endpoint settings", got, err)
	}
}

func TestHandshakeFailureText(t *testing.T) {
	dialErr := errors.New("synthetic dial failure")
	for _, tc := range []struct {
		name       string
		protocol   TransportProtocol
		dialErr    error
		reply      []byte
		cause      error
		wantClass  string
		handshake  string
		wantCloses int
	}{
		{"enh malformed", TransportENH, nil, []byte{0x80}, ebuserrors.ErrInvalidPayload, "invalid_payload",
			", handshake=(init_attempts=1, features_seen=none, payload_class=invalid_payload)", 1},
		{"ens closed", TransportENS, nil, nil, ebuserrors.ErrTransportClosed, "transport_closed",
			", handshake=(init_attempts=1, features_seen=none, payload_class=transport_closed)", 1},
		{"failed dial", TransportENH, dialErr, nil, dialErr, "start_failed", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &openTransportConn{}
			conn.read.Write(tc.reply)
			dials := 0
			cfg := Config{TransportConfig: TransportConfig{
				Protocol: tc.protocol, Network: "tcp", Address: "adapter.invalid:9999",
				Dial: func(context.Context, string, string, time.Duration) (net.Conn, error) {
					dials++
					if tc.dialErr != nil {
						return nil, tc.dialErr
					}
					return conn, nil
				},
			}}
			tr, closeFn, err := OpenTransport(context.Background(), cfg)
			if tr != nil || closeFn != nil || !errors.Is(err, tc.cause) || OpenFailureClass(err) != tc.wantClass ||
				dials != 1 || conn.closes != tc.wantCloses || HandshakeText(err) != tc.handshake {
				t.Fatalf("open = (%T, %t, %v), class = %q, dials = %d, closes = %d, handshake = %q",
					tr, closeFn != nil, err, OpenFailureClass(err), dials, conn.closes, HandshakeText(err))
			}
			var failure *HandshakeFailure
			if tc.handshake != "" && (!errors.As(err, &failure) || failure.Error() != failure.Unwrap().Error()) {
				t.Fatalf("open error = %v; want handshake failure preserving cause text", err)
			}
		})
	}

	for _, tc := range []struct {
		cause error
		want  string
	}{
		{ebuserrors.ErrInvalidPayload, "invalid_payload"},
		{ebuserrors.ErrTimeout, "timeout"},
		{ebuserrors.ErrTransportClosed, "transport_closed"},
		{ebuserrors.ErrAdapterHostError, "adapter_host_error"},
		{ebuserrors.ErrAdapterReset, "adapter_reset"},
		{errors.New("unexpected"), "failed"},
	} {
		if got := handshakePayloadClass(fmt.Errorf("synthetic INIT failure: %w", tc.cause)); got != tc.want {
			t.Errorf("payload class of %v = %q; want %q", tc.cause, got, tc.want)
		}
	}
}
