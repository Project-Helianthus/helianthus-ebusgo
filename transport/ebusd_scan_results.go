//go:build !tinygo

package transport

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EbusdScanResult is a cached ebusd scan result row. SerialNumber joins
// the nonempty serial components in response order with hyphens.
type EbusdScanResult struct {
	Address         byte
	Manufacturer    string
	DeviceID        string
	SoftwareVersion string
	HardwareVersion string
	SerialNumber    string
}

// ReadEbusdScanResults sends the cached-result request on a dedicated
// command connection. It takes ownership of conn and closes it on return
// or cancellation. A blank line ends the response. Malformed rows are
// ignored, and response errors are returned with the complete rows read.
func ReadEbusdScanResults(ctx context.Context, conn net.Conn, readTimeout, writeTimeout time.Duration) (rows []EbusdScanResult, err error) {
	closeConn := sync.OnceFunc(func() { _ = conn.Close() })
	defer closeConn()
	stop := context.AfterFunc(ctx, closeConn)
	defer stop()
	defer func() {
		if ctxErr := ctx.Err(); err != nil && ctxErr != nil {
			err = ctxErr
		}
	}()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if writeTimeout > 0 {
		if err := conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
			return nil, err
		}
	}
	const command = "scan result\n"
	n, err := io.WriteString(conn, command)
	if err != nil {
		return nil, err
	}
	if n != len(command) {
		return nil, io.ErrShortWrite
	}

	if readTimeout > 0 {
		if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			return nil, err
		}
	}
	reader := bufio.NewReader(conn)
	rows = make([]EbusdScanResult, 0)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return rows, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return rows, nil
		}
		if row, ok := parseEbusdScanResult(line); ok {
			rows = append(rows, row)
		}
	}
}

func parseEbusdScanResult(line string) (EbusdScanResult, bool) {
	if strings.HasPrefix(strings.ToLower(line), "err") {
		return EbusdScanResult{}, false
	}
	fields := strings.Split(line, ";")
	if len(fields) < 5 {
		return EbusdScanResult{}, false
	}
	address, err := strconv.ParseUint(strings.TrimSpace(fields[0]), 16, 8)
	if err != nil {
		return EbusdScanResult{}, false
	}
	var serialParts []string
	for _, field := range fields[5:] {
		if part := strings.TrimSpace(field); part != "" {
			serialParts = append(serialParts, part)
		}
	}
	return EbusdScanResult{
		Address:         byte(address),
		Manufacturer:    strings.TrimSpace(fields[1]),
		DeviceID:        strings.TrimSpace(fields[2]),
		SoftwareVersion: strings.TrimSpace(fields[3]),
		HardwareVersion: strings.TrimSpace(fields[4]),
		SerialNumber:    strings.Join(serialParts, "-"),
	}, true
}
