//go:build !tinygo

package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"testing"
	"time"
)

const scanResultLine = "15; Example ; FAMILY-A ; 0507 ; 1704 ; P1 ; ; P2 ; P3 "

var scanResultRow = EbusdScanResult{
	Address: 0x15, Manufacturer: "Example", DeviceID: "FAMILY-A",
	SoftwareVersion: "0507", HardwareVersion: "1704", SerialNumber: "P1-P2-P3",
}

func TestReadEbusdScanResultsResponse(t *testing.T) {
	const secondLine = "0b;Other;FAMILY-B;0123;4567"
	secondRow := EbusdScanResult{
		Address: 0x0b, Manufacturer: "Other", DeviceID: "FAMILY-B",
		SoftwareVersion: "0123", HardwareVersion: "4567",
	}
	for _, tc := range []struct {
		name     string
		response string
		want     []EbusdScanResult
		wantErr  error
	}{
		{
			name: "ordered rows and terminator",
			response: scanResultLine + "\r\n" +
				"eRr: failed\n15;too;short\nZZ;Bad;FAMILY;0000;0000\n100;Bad;FAMILY;0000;0000\n" +
				secondLine + "\n" + scanResultLine + "\n \t\r\n" +
				"21;Third;FAMILY-C;0101;0202\n",
			want: []EbusdScanResult{scanResultRow, secondRow, scanResultRow},
		},
		{name: "empty response", response: "\n", want: []EbusdScanResult{}},
		{name: "EOF before response", want: []EbusdScanResult{}, wantErr: io.EOF},
		{
			name:     "EOF discards unterminated row",
			response: scanResultLine + "\n" + secondLine,
			want:     []EbusdScanResult{scanResultRow}, wantErr: io.EOF,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, peer := newScanCommandPipe(t)
			server := make(chan error, 1)
			go func() {
				defer func() { _ = peer.Close() }()
				if err := expectScanResultCommand(peer); err != nil {
					server <- err
					return
				}
				if _, err := io.WriteString(peer, tc.response); err != nil {
					server <- err
					return
				}
				if tc.wantErr == nil {
					server <- expectScanResultClose(peer)
					return
				}
				server <- nil
			}()
			got, err := ReadEbusdScanResults(context.Background(), client, time.Second, time.Second)
			if !reflect.DeepEqual(got, tc.want) || !errors.Is(err, tc.wantErr) {
				t.Errorf("rows = %#v, error = %v, want %#v and %v", got, err, tc.want, tc.wantErr)
			}
			if err := <-server; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReadEbusdScanResultsTimeout(t *testing.T) {
	t.Run("write", func(t *testing.T) {
		client, peer := newScanCommandPipe(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if got, err := ReadEbusdScanResults(ctx, client, 0, 25*time.Millisecond); got != nil || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("rows = %v, error = %v, want nil and a write timeout", got, err)
		}
		if err := expectScanResultClose(peer); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("read", func(t *testing.T) {
		client, peer := newScanCommandPipe(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		server := make(chan error, 1)
		go func() {
			defer func() { _ = peer.Close() }()
			if err := expectScanResultCommand(peer); err != nil {
				server <- err
				return
			}
			if _, err := io.WriteString(peer, scanResultLine+"\n"); err != nil {
				server <- err
				return
			}
			server <- expectScanResultClose(peer)
		}()
		got, err := ReadEbusdScanResults(ctx, client, 100*time.Millisecond, time.Second)
		if !reflect.DeepEqual(got, []EbusdScanResult{scanResultRow}) || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("rows = %#v, error = %v, want one row and a read timeout", got, err)
		}
		if err := <-server; err != nil {
			t.Fatal(err)
		}
	})
}

func TestReadEbusdScanResultsCancellation(t *testing.T) {
	client, peer := newScanCommandPipe(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := make(chan error, 1)
	go func() {
		defer func() { _ = peer.Close() }()
		if err := expectScanResultCommand(peer); err != nil {
			server <- err
			return
		}
		if _, err := io.WriteString(peer, scanResultLine+"\n"); err != nil {
			server <- err
			return
		}
		cancel()
		server <- expectScanResultClose(peer)
	}()
	got, err := ReadEbusdScanResults(ctx, client, 0, time.Second)
	if !reflect.DeepEqual(got, []EbusdScanResult{scanResultRow}) || !errors.Is(err, context.Canceled) {
		t.Errorf("rows = %#v, error = %v, want one row and context.Canceled", got, err)
	}
	if err := <-server; err != nil {
		t.Fatal(err)
	}
}

func newScanCommandPipe(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = peer.Close()
	})
	if err := peer.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return client, peer
}

func expectScanResultCommand(peer net.Conn) error {
	const command = "scan result\n"
	var got [len(command)]byte
	if _, err := io.ReadFull(peer, got[:]); err != nil {
		return err
	}
	if string(got[:]) != command {
		return fmt.Errorf("ebusd request = %q, want %q", got, command)
	}
	return nil
}

func expectScanResultClose(peer net.Conn) error {
	data, err := io.ReadAll(peer)
	if err != nil {
		return err
	}
	if len(data) != 0 {
		return fmt.Errorf("unexpected bytes after request: %q", data)
	}
	return nil
}
