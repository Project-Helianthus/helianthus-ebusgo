package matrix

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

// The clients of the three cells that assert what an external session of the
// mux receives: broadcasts (AD05), its own echoes only (AD08), and reserved
// byte values as the two wire symbols (AD12).

const (
	invariantBroadcastListen = "AD05"
	invariantEchoPair        = "AD08"
	invariantEscapedReads    = "AD12"
)

// The ebusd command lines of the listen-only client. Both act on ebusd's own
// record of what it received and send nothing to the bus.
const (
	ebusdGrabStart  = "grab"
	ebusdGrabResult = "grab result all"
)

var errBroadcastNotReceived = errors.New("ebusd received no broadcast telegram in the case window")

// CheckEbusdListenCommand admits exactly the two lines of the listen-only
// ebusd client. CheckEbusdCommand, which the guarded relay applies, does not
// admit them.
func CheckEbusdListenCommand(line string) error {
	switch line {
	case ebusdGrabStart, ebusdGrabResult:
		return nil
	}
	return fmt.Errorf("%w: ebusd command %q is not a listen command", ErrWriteGuardRefused, line)
}

// BroadcastListenRecord is the client record of AD05.
type BroadcastListenRecord struct {
	Commands []string `json:"commands"`
	// First and Last are ebusd's total count of grabbed broadcast telegrams
	// at the start and at the end of the case window.
	First    uint64 `json:"broadcasts_first"`
	Last     uint64 `json:"broadcasts_last"`
	Received uint64 `json:"broadcasts_received"`
	Error    string `json:"error,omitempty"`
}

// grabbedBroadcasts sums the counts of the broadcast entries of a grab
// result. An entry is "QQZZPBSBNN.. [/ ..] = count[: name]" and is a
// broadcast when ZZ is the broadcast address. Other lines are not counted.
func grabbedBroadcasts(lines []string) uint64 {
	var total uint64
	for _, line := range lines {
		telegram, rest, found := strings.Cut(line, "=")
		fields := strings.Fields(telegram)
		if !found || len(fields) == 0 {
			continue
		}
		raw, err := hex.DecodeString(fields[0])
		if err != nil || len(raw) < 5 || raw[1] != protocol.AddressBroadcast {
			continue
		}
		number, _, _ := strings.Cut(strings.TrimSpace(rest), ":")
		count, err := strconv.ParseUint(strings.TrimSpace(number), 10, 32)
		if err != nil {
			continue
		}
		total += count
	}
	return total
}

// ebusdListen sends one listen command on its own command-port connection.
func (runner *Runner) ebusdListen(ctx context.Context, command string) ([]string, error) {
	if err := CheckEbusdListenCommand(command); err != nil {
		return nil, err
	}
	conn, err := runner.dial(ctx, runner.options.EbusdCommandAddr)
	if err != nil {
		return nil, fmt.Errorf("dial ebusd command port: %w", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(clientStepTimeout))
	if _, err := io.WriteString(conn, command+"\n"); err != nil {
		return nil, fmt.Errorf("write %q: %w", command, err)
	}
	lines, err := readEbusdAnswer(bufio.NewReader(conn))
	if err != nil {
		return nil, fmt.Errorf("answer to %q: %w", command, err)
	}
	if len(lines) > 0 && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(lines[0])), "ERR") {
		return nil, fmt.Errorf("ebusd answered ERR to %q", command)
	}
	return lines, nil
}

// runBroadcastListener reads ebusd's broadcast count at the start of the case
// window and again when the smoke command has ended.
func (runner *Runner) runBroadcastListener(ctx context.Context, smokeDone <-chan struct{}) (BroadcastListenRecord, error) {
	record := BroadcastListenRecord{}
	fail := func(err error) (BroadcastListenRecord, error) {
		record.Error = err.Error()
		return record, err
	}
	read := func(command string) ([]string, error) {
		record.Commands = append(record.Commands, command)
		return runner.ebusdListen(ctx, command)
	}
	if _, err := read(ebusdGrabStart); err != nil {
		return fail(err)
	}
	first, err := read(ebusdGrabResult)
	if err != nil {
		return fail(err)
	}
	record.First = grabbedBroadcasts(first)
	select {
	case <-smokeDone:
		return fail(errors.New("the smoke command ended before ebusd's first reading: no common window"))
	default:
	}
	select {
	case <-smokeDone:
	case <-ctx.Done():
		return fail(fmt.Errorf("waiting for the end of the case window: %w", ctx.Err()))
	}
	last, err := read(ebusdGrabResult)
	if err != nil {
		return fail(err)
	}
	record.Last = grabbedBroadcasts(last)
	if record.Last <= record.First {
		return fail(fmt.Errorf("%w (count %d, then %d)", errBroadcastNotReceived, record.First, record.Last))
	}
	record.Received = record.Last - record.First
	return record, nil
}

// guardContenderTelegrams applies the write guard to every telegram of a
// client before the first connection is opened.
func guardContenderTelegrams(source byte, telegrams []GuardTelegram) ([]RequestType, error) {
	if !protocol.IsInitiatorCapableAddress(source) {
		return nil, fmt.Errorf("%w: source 0x%02X is not an initiator address", ErrWriteGuardRefused, source)
	}
	types := make([]RequestType, 0, len(telegrams))
	for _, telegram := range telegrams {
		requestType, err := ClassifyTelegram(telegram)
		if err != nil {
			return nil, err
		}
		types = append(types, requestType)
	}
	return types, nil
}

// EchoClientRecord is what one of the two AD08 clients did.
type EchoClientRecord struct {
	Source string `json:"source"`
	ContenderResult
}

// EchoPairRecord is the client record of AD08.
type EchoPairRecord struct {
	Clients [2]EchoClientRecord `json:"clients"`
}

// runEchoPair has two external sessions transact in the same window. Each
// round both bid at once; every SEND of either session must be answered by
// exactly the symbol it sent.
func (runner *Runner) runEchoPair(ctx context.Context) (EchoPairRecord, error) {
	record := EchoPairRecord{}
	sources := [2]byte{runner.workload.initiator, otherInitiator(runner.workload.initiator)}
	telegrams := IdentificationWorkload(runner.workload.target, contenderTelegramCount)
	for index, source := range sources {
		client := &record.Clients[index]
		client.Source = fmt.Sprintf("0x%02X", source)
		client.Transactions = len(telegrams)
		types, err := guardContenderTelegrams(source, telegrams)
		if err != nil {
			client.RefusedBeforeWrite = true
			client.Error = err.Error()
			return record, err
		}
		client.RequestTypes = types
	}
	var sessions [2]*enhContenderSession
	for index := range sessions {
		session, err := runner.openContenderSession(ctx)
		if err != nil {
			record.Clients[index].Error = err.Error()
			return record, err
		}
		defer func() { _ = session.conn.Close() }()
		sessions[index] = session
	}
	for _, telegram := range telegrams {
		var round sync.WaitGroup
		var failures [2]error
		for index := range sessions {
			round.Add(1)
			go func() {
				defer round.Done()
				client := &record.Clients[index]
				failed, err := sessions[index].transact(sources[index], telegram, 5)
				client.ArbitrationFailed += failed
				if err != nil {
					failures[index] = fmt.Errorf("client %s: %w", client.Source, err)
					client.Error = err.Error()
					// A failed session may still own the bus.
					_ = sessions[index].conn.Close()
					return
				}
				client.Completed++
			}()
		}
		round.Wait()
		if err := errors.Join(failures[:]...); err != nil {
			return record, err
		}
	}
	return record, nil
}

// escapedReadWorkload returns four B524 register reads from source to target:
// one with 0xA9 in the data, one with 0xAA in the data, and one each whose
// request CRC is 0xA9 and 0xAA. The data is 02 00 GG II RR RR: a read of one
// register, so the write guard admits each of them unchanged.
func escapedReadWorkload(source byte, target byte) ([]GuardTelegram, error) {
	read := func(registerLow byte, registerHigh byte) GuardTelegram {
		return GuardTelegram{Target: target, Primary: 0xB5, Secondary: 0x24,
			Data: []byte{0x02, 0x00, 0x00, 0x00, registerLow, registerHigh}}
	}
	reserved := func(value byte) bool { return value == protocol.SymbolEscape || value == protocol.SymbolSyn }
	withCRC := func(want byte) (GuardTelegram, error) {
		for value := 0; value <= 0xFFFF; value++ {
			low, high := byte(value), byte(value>>8)
			if reserved(low) || reserved(high) {
				continue
			}
			telegram := read(low, high)
			if requestCRC(source, telegram) == want {
				return telegram, nil
			}
		}
		return GuardTelegram{}, fmt.Errorf("no register read from 0x%02X to 0x%02X has the request CRC 0x%02X", source, target, want)
	}
	telegrams := []GuardTelegram{read(protocol.SymbolEscape, 0x00), read(protocol.SymbolSyn, 0x00)}
	for _, want := range []byte{protocol.SymbolEscape, protocol.SymbolSyn} {
		telegram, err := withCRC(want)
		if err != nil {
			return nil, err
		}
		telegrams = append(telegrams, telegram)
	}
	return telegrams, nil
}

// requestCRC is the CRC of the request that source sends for telegram.
func requestCRC(source byte, telegram GuardTelegram) byte {
	logical := append([]byte{source, telegram.Target, telegram.Primary, telegram.Secondary, byte(len(telegram.Data))}, telegram.Data...)
	return protocol.CRC(logical)
}

// EscapedRead is one read of the AD12 workload, as logical bytes.
type EscapedRead struct {
	Data string `json:"data"`
	CRC  string `json:"request_crc"`
}

// EscapedReadRecord is the client record of AD12.
type EscapedReadRecord struct {
	Reads    []EscapedRead   `json:"reads"`
	Workload ContenderResult `json:"workload"`
}

// runEscapedReads sends the reads that carry reserved byte values through one
// external session, which verifies every wire symbol of each request.
func (runner *Runner) runEscapedReads(ctx context.Context) (EscapedReadRecord, error) {
	record := EscapedReadRecord{}
	fail := func(err error) (EscapedReadRecord, error) {
		record.Workload.Error = err.Error()
		return record, err
	}
	source := runner.workload.initiator
	telegrams, err := escapedReadWorkload(source, runner.workload.target)
	if err != nil {
		return fail(err)
	}
	record.Workload.Transactions = len(telegrams)
	types, err := guardContenderTelegrams(source, telegrams)
	if err != nil {
		record.Workload.RefusedBeforeWrite = true
		return fail(err)
	}
	record.Workload.RequestTypes = types
	for _, telegram := range telegrams {
		record.Reads = append(record.Reads, EscapedRead{
			Data: fmt.Sprintf("% X", telegram.Data),
			CRC:  fmt.Sprintf("0x%02X", requestCRC(source, telegram)),
		})
	}
	session, err := runner.openContenderSession(ctx)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = session.conn.Close() }()
	for index, telegram := range telegrams {
		failed, err := session.transact(source, telegram, 5)
		record.Workload.ArbitrationFailed += failed
		if err != nil {
			return fail(fmt.Errorf("read %d (data %s, CRC %s): %w", index+1, record.Reads[index].Data, record.Reads[index].CRC, err))
		}
		record.Workload.Completed++
	}
	return record, nil
}
