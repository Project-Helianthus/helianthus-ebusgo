//go:build !tinygo

package engine

import (
	"context"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

func TestReadEbusdScanResultsTransportSelection(t *testing.T) {
	const commandAddress = "scan.example:8888"
	for _, tc := range []struct {
		name        string
		cfg         TransportConfig
		wantAddress string
		wantErr     error
	}{
		{name: "TCP", cfg: TransportConfig{Protocol: TransportEbusdTCP, Network: "tcp", Address: commandAddress}, wantAddress: commandAddress},
		{name: "alias", cfg: TransportConfig{Protocol: " EBUSD ", Network: " TCP ", Address: " " + commandAddress + " "}, wantAddress: commandAddress},
		{name: "URI", cfg: TransportConfig{Protocol: TransportENH, Address: "ebusd-tcp://" + commandAddress}, wantAddress: commandAddress},
		{name: "URI selects ENH", cfg: TransportConfig{Protocol: TransportEbusdTCP, Address: "enh://" + commandAddress}},
		{name: "raw TCP", cfg: TransportConfig{Protocol: TransportTCPPlain, Network: "tcp", Address: commandAddress}},
		{name: "UDP", cfg: TransportConfig{Protocol: TransportEbusdTCP, Network: "udp", Address: commandAddress}},
		{name: "Unix", cfg: TransportConfig{Address: "ebusd-tcp:///example/ebusd.sock"}},
		{name: "missing address", cfg: TransportConfig{Protocol: TransportEbusdTCP, Network: "tcp"}},
		{name: "invalid URI", cfg: TransportConfig{Address: "ebusd-tcp://scan.example"}, wantErr: ebuserrors.ErrInvalidPayload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn := &openTransportConn{}
			conn.read.WriteString("0a;Example;FAMILY;0102;0304\n\n")
			const dialTimeout = time.Second
			const readTimeout = 2 * time.Second
			const writeTimeout = 3 * time.Second
			tc.cfg.DialTimeout = dialTimeout
			tc.cfg.ReadTimeout = readTimeout
			tc.cfg.WriteTimeout = writeTimeout
			start := time.Now()
			dials := 0
			tc.cfg.Dial = func(dialCtx context.Context, network, address string, timeout time.Duration) (net.Conn, error) {
				dials++
				if tc.wantAddress == "" {
					t.Fatal("dial called for an unselected transport")
				}
				if network != "tcp" || address != tc.wantAddress || timeout != dialTimeout {
					t.Fatalf("dial(%q, %q, %v), want tcp, %q, %v", network, address, timeout, tc.wantAddress, dialTimeout)
				}
				deadline, ok := dialCtx.Deadline()
				if !ok || deadline.Before(start.Add(dialTimeout)) || deadline.After(time.Now().Add(dialTimeout)) {
					t.Fatalf("dial deadline = %v, want the configured timeout", deadline)
				}
				return conn, nil
			}
			got, err := ReadEbusdScanResults(ctx, tc.cfg)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantAddress == "" {
				if got != nil || conn.closes != 0 {
					t.Fatalf("rows = %v, closes = %d, want nil and no close", got, conn.closes)
				}
				return
			}
			want := []transport.EbusdScanResult{{
				Address: 0x0a, Manufacturer: "Example", DeviceID: "FAMILY",
				SoftwareVersion: "0102", HardwareVersion: "0304",
			}}
			if !reflect.DeepEqual(got, want) || dials != 1 || conn.closes != 1 || conn.written.String() != "scan result\n" {
				t.Fatalf("rows = %#v, dials = %d, closes = %d, request = %q", got, dials, conn.closes, conn.written.String())
			}
			end := time.Now()
			if conn.readDeadline.Before(start.Add(readTimeout)) || conn.readDeadline.After(end.Add(readTimeout)) {
				t.Errorf("read deadline = %v from start, want %v", conn.readDeadline.Sub(start), readTimeout)
			}
			if conn.writeDeadline.Before(start.Add(writeTimeout)) || conn.writeDeadline.After(end.Add(writeTimeout)) {
				t.Errorf("write deadline = %v from start, want %v", conn.writeDeadline.Sub(start), writeTimeout)
			}
		})
	}
}

func TestReadEbusdScanResultsDialErrors(t *testing.T) {
	dialErr := errors.New("synthetic dial error")
	for _, tc := range []struct {
		name   string
		cancel bool
		want   error
	}{
		{name: "dial error", want: dialErr},
		{name: "already canceled", cancel: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			conn := &openTransportConn{}
			if tc.cancel {
				cancel()
			}
			cfg := TransportConfig{
				Address: "ebusd-tcp://scan.example:8888",
				Dial: func(context.Context, string, string, time.Duration) (net.Conn, error) {
					if tc.cancel {
						t.Fatal("dial called after cancellation")
					}
					return conn, dialErr
				},
			}
			got, err := ReadEbusdScanResults(ctx, cfg)
			if got != nil || !errors.Is(err, tc.want) {
				t.Fatalf("rows = %v, error = %v, want nil and %v", got, err, tc.want)
			}
			if !tc.cancel && (conn.closes != 1 || conn.written.Len() != 0) {
				t.Fatalf("closes = %d, request = %q, want one close and no command", conn.closes, conn.written.String())
			}
		})
	}
}

func TestReadEbusdScanResultsKeepsRawConnectionIndependent(t *testing.T) {
	raw, command := &openTransportConn{}, &openTransportConn{}
	command.read.WriteString("\n")
	dials := 0
	cfg := TransportConfig{
		Protocol: TransportEbusdTCP, Network: "tcp", Address: "scan.example:8888",
		Dial: func(context.Context, string, string, time.Duration) (net.Conn, error) {
			dials++
			switch dials {
			case 1:
				return raw, nil
			case 2:
				return command, nil
			default:
				t.Fatal("unexpected dial")
				return nil, nil
			}
		},
	}
	ctx := context.Background()
	tr, closeRaw, err := OpenTransport(ctx, Config{TransportConfig: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeRaw() })
	if _, err := tr.Write([]byte{0x31}); err != nil {
		t.Fatal(err)
	}
	if rows, err := ReadEbusdScanResults(ctx, cfg); dials != 2 || rows == nil || len(rows) != 0 || err != nil {
		t.Fatalf("dials = %d, rows = %#v, error = %v, want two dials and an empty result", dials, rows, err)
	}
	if raw.closes != 0 || raw.written.Len() != 0 || command.closes != 1 || command.written.String() != "scan result\n" {
		t.Fatalf("raw closes = %d, raw request = %q, command closes = %d, command request = %q", raw.closes, raw.written.String(), command.closes, command.written.String())
	}
	if b, err := tr.ReadByte(); b != 0x31 || err != nil {
		t.Fatalf("raw echo = %02x, %v, want 31, nil", b, err)
	}
}
