package matrix

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// scriptedMux models what external sessions of the mux ENH listener see:
// bids are granted in arrival order on an idle bus, every wire symbol is
// delivered to every session as one RECEIVED, and a scripted target answers
// each request with a response that carries 0xA9 and 0xAA. Each fault knob
// breaks one of the three behaviours the cells assert.
type scriptedMux struct {
	// dropBroadcasts keeps broadcast telegrams from the sessions.
	dropBroadcasts bool
	// crossEcho answers a SEND with the symbol another session sent at the
	// same position of its last telegram.
	crossEcho bool
	// collapseSentPair answers the suffix of a sent escape pair with the
	// logical byte, not the wire symbol.
	collapseSentPair bool
	// collapseResponsePair delivers a response escape pair as its one
	// logical byte.
	collapseResponsePair bool

	mu       sync.Mutex
	sessions []*scriptedSession
	owner    *scriptedSession
	bids     []scriptedBid
	// wire holds the owner's symbols since the grant.
	wire     []byte
	answered bool
	requests [][]byte // wire symbols of each completed request, source first
}

type scriptedSession struct {
	out  chan []byte
	done chan struct{}
	// last holds the symbols of the last transaction this session finished.
	last []byte
}

type scriptedBid struct {
	session   *scriptedSession
	initiator byte
}

var scriptedResponse = []byte{protocol.SymbolEscape, protocol.SymbolSyn}

func (session *scriptedSession) write(command transport.ENHCommand, data byte) {
	frame := transport.EncodeENH(command, data)
	select {
	case session.out <- frame[:]:
	case <-session.done:
	}
}

// deliver sends one wire symbol to every session. Caller holds mux.mu.
func (mux *scriptedMux) deliver(symbol byte) {
	for _, session := range mux.sessions {
		session.write(transport.ENHResReceived, symbol)
	}
}

// grant hands an idle bus to the oldest bid. Caller holds mux.mu.
func (mux *scriptedMux) grant() {
	if mux.owner != nil || len(mux.bids) == 0 {
		return
	}
	bid := mux.bids[0]
	mux.bids = mux.bids[1:]
	mux.owner, mux.wire, mux.answered = bid.session, []byte{bid.initiator}, false
	bid.session.write(transport.ENHResStarted, bid.initiator)
}

// broadcast delivers one broadcast telegram and then an INFO frame, which
// marks that everything before it was delivered.
func (mux *scriptedMux) broadcast() {
	mux.mu.Lock()
	defer mux.mu.Unlock()
	logical := []byte{0x10, protocol.AddressBroadcast, 0x07, 0x00, 0x02, 0x01, 0x02}
	logical = append(logical, protocol.CRC(logical))
	if !mux.dropBroadcasts {
		for _, symbol := range append(escapeSymbols(logical), protocol.SymbolSyn) {
			mux.deliver(symbol)
		}
	}
	for _, session := range mux.sessions {
		session.write(transport.ENHResInfo, 0x00)
	}
}

// send takes one SEND of the session. Caller holds mux.mu.
func (mux *scriptedMux) send(session *scriptedSession, symbol byte) {
	if mux.owner != session {
		session.write(transport.ENHResErrorHost, 0x00)
		return
	}
	position := len(mux.wire) - 1
	echo := symbol
	if mux.crossEcho {
		for _, other := range mux.sessions {
			if other != session && position+1 < len(other.last) {
				echo = other.last[position+1]
			}
		}
	}
	if mux.collapseSentPair && position > 0 && mux.wire[len(mux.wire)-1] == protocol.SymbolEscape {
		echo = protocol.SymbolEscape + symbol
	}
	mux.wire = append(mux.wire, symbol)
	for _, other := range mux.sessions {
		if other == session {
			other.write(transport.ENHResReceived, echo)
			continue
		}
		other.write(transport.ENHResReceived, symbol)
	}
	if symbol == protocol.SymbolSyn {
		session.last = mux.wire
		mux.owner = nil
		mux.grant()
		return
	}
	if mux.answered {
		return
	}
	logical, whole := unescapeSymbols(mux.wire)
	if !whole || len(logical) < 5 || len(logical) != 5+int(logical[4])+1 ||
		logical[len(logical)-1] != protocol.CRC(logical[:len(logical)-1]) {
		return
	}
	mux.answered = true
	mux.requests = append(mux.requests, append([]byte(nil), mux.wire...))
	mux.deliver(protocol.SymbolAck)
	response := append([]byte{byte(len(scriptedResponse))}, scriptedResponse...)
	response = append(response, protocol.CRC(response))
	for _, value := range response {
		symbols := escapeSymbols([]byte{value})
		if mux.collapseResponsePair && len(symbols) == 2 {
			symbols = []byte{value}
		}
		for _, wireSymbol := range symbols {
			mux.deliver(wireSymbol)
		}
	}
}

func (mux *scriptedMux) serve(conn net.Conn) {
	session := &scriptedSession{out: make(chan []byte, 4096), done: make(chan struct{})}
	go func() {
		for {
			select {
			case <-session.done:
				return
			case frame := <-session.out:
				if _, err := conn.Write(frame); err != nil {
					return
				}
			}
		}
	}()
	mux.mu.Lock()
	mux.sessions = append(mux.sessions, session)
	mux.mu.Unlock()
	defer func() {
		close(session.done)
		_ = conn.Close()
		mux.mu.Lock()
		defer mux.mu.Unlock()
		for index, other := range mux.sessions {
			if other == session {
				mux.sessions = append(mux.sessions[:index], mux.sessions[index+1:]...)
				break
			}
		}
		if mux.owner == session {
			mux.owner = nil
			mux.grant()
		}
	}()
	var parser transport.ENHParser
	buffer := make([]byte, 64)
	for {
		count, err := conn.Read(buffer)
		if err != nil {
			return
		}
		messages, err := parser.Parse(buffer[:count])
		if err != nil {
			return
		}
		mux.mu.Lock()
		for _, message := range messages {
			switch message.Command {
			case transport.ENHReqInit:
				session.write(transport.ENHResResetted, message.Data)
			case transport.ENHReqStart:
				if message.Data == protocol.SymbolSyn {
					continue
				}
				mux.bids = append(mux.bids, scriptedBid{session: session, initiator: message.Data})
				mux.grant()
			case transport.ENHReqSend:
				mux.send(session, message.Data)
			}
		}
		mux.mu.Unlock()
	}
}

func (mux *scriptedMux) completed() [][]byte {
	mux.mu.Lock()
	defer mux.mu.Unlock()
	return append([][]byte(nil), mux.requests...)
}

// scriptedEbusd is an ebusd behind the scripted mux: it counts the broadcast
// telegrams its mux session receives and reports them on its command port.
type scriptedEbusd struct {
	mux *scriptedMux
	// afterFirstResult runs once, after the first grab result was answered.
	afterFirstResult func()
	// synced receives one value per INFO frame on the mux session.
	synced chan struct{}
	// beforeAnswer runs before each command is answered.
	beforeAnswer func()

	mu       sync.Mutex
	grabbed  map[string]int
	commands []string
	results  int
}

// listen connects the ebusd session to the mux and counts its broadcasts.
func (ebusd *scriptedEbusd) listen(t *testing.T) {
	t.Helper()
	client, server := net.Pipe()
	go ebusd.mux.serve(server)
	t.Cleanup(func() { _ = client.Close() })
	frame := transport.EncodeENH(transport.ENHReqInit, 0x00)
	if _, err := client.Write(frame[:]); err != nil {
		t.Fatalf("ebusd INIT: %v", err)
	}
	ready := make(chan struct{})
	go func() {
		var parser transport.ENHParser
		var wire []byte
		buffer := make([]byte, 64)
		for {
			count, err := client.Read(buffer)
			if err != nil {
				return
			}
			messages, err := parser.Parse(buffer[:count])
			if err != nil {
				return
			}
			for _, message := range messages {
				switch message.Command {
				case transport.ENHResResetted:
					close(ready)
				case transport.ENHResInfo:
					ebusd.synced <- struct{}{}
				case transport.ENHResReceived:
					if message.Data != protocol.SymbolSyn {
						wire = append(wire, message.Data)
						continue
					}
					logical, whole := unescapeSymbols(wire)
					wire = nil
					if whole && len(logical) > 5 && logical[1] == protocol.AddressBroadcast {
						ebusd.mu.Lock()
						ebusd.grabbed[hex.EncodeToString(logical[:len(logical)-1])]++
						ebusd.mu.Unlock()
					}
				}
			}
		}
	}()
	<-ready
}

func (ebusd *scriptedEbusd) dial() net.Conn {
	client, server := net.Pipe()
	go func() {
		defer func() { _ = server.Close() }()
		reader := bufio.NewReader(server)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.TrimRight(line, "\r\n")
		if ebusd.beforeAnswer != nil {
			ebusd.beforeAnswer()
		}
		ebusd.mu.Lock()
		ebusd.commands = append(ebusd.commands, command)
		answer, first := "done", false
		if command == ebusdGrabResult {
			// An entry that is no broadcast is never counted.
			lines := []string{"3115070400 / 0ab5 = 7: scan"}
			for telegram, count := range ebusd.grabbed {
				lines = append(lines, fmt.Sprintf("%s = %d", telegram, count))
			}
			answer = strings.Join(lines, "\n")
			ebusd.results++
			first = ebusd.results == 1
		}
		ebusd.mu.Unlock()
		if _, err := io.WriteString(server, answer+"\n\n"); err != nil {
			return
		}
		if first && ebusd.afterFirstResult != nil {
			ebusd.afterFirstResult()
		}
	}()
	return client
}

// newScriptedFixture runs cases of a runner whose mux is the scripted one.
func newScriptedFixture(t *testing.T, cases []string, mutate func(*RunnerOptions)) (*executeFixture, *scriptedMux) {
	t.Helper()
	fixture, err := newExecuteFixture(t, cases, mutate)
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	mux := &scriptedMux{}
	fixture.runner.dial = func(_ context.Context, address string) (net.Conn, error) {
		if address != "mux.invalid:1" {
			return nil, fmt.Errorf("unexpected dial %q", address)
		}
		client, server := net.Pipe()
		go mux.serve(server)
		return client, nil
	}
	return fixture, mux
}

func runClientCell(t *testing.T, fixture *executeFixture, record any) (CaseVerdict, commandResult) {
	t.Helper()
	verdicts, err := fixture.runner.Run(context.Background())
	if err != nil {
		t.Fatalf("Run error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(fixture.output, verdicts[0].CaseID, "logs", "client.json"))
	if err != nil {
		t.Fatalf("read client record: %v", err)
	}
	if err := json.Unmarshal(data, &struct{ Record any }{Record: record}); err != nil {
		t.Fatalf("decode client record: %v", err)
	}
	return verdicts[0], clientResultOf(verdicts[0])
}

func assertCellResult(t *testing.T, verdict CaseVerdict, client commandResult, want string) {
	t.Helper()
	if want == "" {
		if verdict.Outcome != caseOutcomePass || client.Status != actualStatusPassed {
			t.Fatalf("verdict %+v, client %+v; want a pass", verdict, client)
		}
		return
	}
	if verdict.Outcome != caseOutcomeFail || client.Status != actualStatusFailed || !strings.Contains(client.Error, want) {
		t.Fatalf("verdict %+v, client %+v; want a failed client naming %q", verdict, client, want)
	}
}

func TestBroadcastCellNeedsBroadcastsAtEbusd(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		drop bool
		want string
	}{
		{name: "broadcasts forwarded"},
		{name: "broadcasts withheld from the session", drop: true, want: errBroadcastNotReceived.Error()},
	} {
		for _, row := range []string{"ENS", "ENH"} {
			tc, row := tc, row
			t.Run(row+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				windowEnd := filepath.Join(t.TempDir(), "window-end")
				fixture, mux := newScriptedFixture(t, []string{row + "-AD05"}, func(options *RunnerOptions) {
					options.SmokeCommand = `: > "$MATRIX_SMOKE_READY_FILE"; while [ ! -e '` + windowEnd + `' ]; do sleep 0.02; done`
				})
				mux.dropBroadcasts = tc.drop
				ebusd := &scriptedEbusd{mux: mux, grabbed: map[string]int{}, synced: make(chan struct{}, 8)}
				ebusd.listen(t)
				ebusd.afterFirstResult = func() {
					mux.broadcast()
					mux.broadcast()
					<-ebusd.synced
					<-ebusd.synced
					if err := os.WriteFile(windowEnd, nil, 0o644); err != nil {
						t.Errorf("end the window: %v", err)
					}
				}
				dialMux := fixture.runner.dial
				fixture.runner.dial = func(ctx context.Context, address string) (net.Conn, error) {
					if address == "ebusd.invalid:1" {
						return ebusd.dial(), nil
					}
					return dialMux(ctx, address)
				}
				var record BroadcastListenRecord
				verdict, client := runClientCell(t, fixture, &record)
				assertCellResult(t, verdict, client, tc.want)
				wantReceived := uint64(2)
				if tc.drop {
					wantReceived = 0
				}
				if record.Received != wantReceived || record.First != 0 || record.Last != wantReceived {
					t.Fatalf("record = %+v; want %d broadcasts received", record, wantReceived)
				}
				ebusd.mu.Lock()
				defer ebusd.mu.Unlock()
				if got := strings.Join(ebusd.commands, "|"); got != "grab|grab result all|grab result all" {
					t.Fatalf("ebusd received %q; want the listen commands only", got)
				}
				if sent := mux.completed(); len(sent) != 0 {
					t.Fatalf("a listen-only cell sent % X", sent)
				}
			})
		}
	}
}

func TestBroadcastCellNeedsACommonWindow(t *testing.T) {
	t.Parallel()

	ended := filepath.Join(t.TempDir(), "smoke-ended")
	fixture, mux := newScriptedFixture(t, []string{"ENH-AD05"}, func(options *RunnerOptions) {
		options.SmokeCommand = `: > "$MATRIX_SMOKE_READY_FILE"; : > '` + ended + `'`
	})
	ebusd := &scriptedEbusd{mux: mux, grabbed: map[string]int{}, synced: make(chan struct{}, 8)}
	ebusd.beforeAnswer = func() {
		for {
			if _, err := os.Stat(ended); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		// The runner sees the command's end shortly after its last line.
		time.Sleep(500 * time.Millisecond)
	}
	fixture.runner.dial = func(context.Context, string) (net.Conn, error) { return ebusd.dial(), nil }
	var record BroadcastListenRecord
	verdict, client := runClientCell(t, fixture, &record)
	assertCellResult(t, verdict, client, "no common window")
}

func TestEchoCellNeedsEachClientToSeeItsOwnEchoes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		cross bool
		want  string
	}{
		{name: "own echoes"},
		{name: "echo of the other client", cross: true, want: "for sent"},
	} {
		for _, row := range []string{"ENS", "ENH"} {
			tc, row := tc, row
			t.Run(row+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				fixture, mux := newScriptedFixture(t, []string{row + "-AD08"}, nil)
				mux.crossEcho = tc.cross
				var record EchoPairRecord
				verdict, client := runClientCell(t, fixture, &record)
				assertCellResult(t, verdict, client, tc.want)
				if tc.cross {
					return
				}
				sources := map[byte]int{}
				for _, wire := range mux.completed() {
					logical, _ := unescapeSymbols(wire)
					sources[logical[0]]++
					onWire := GuardTelegram{Target: logical[1], Primary: logical[2], Secondary: logical[3], Data: logical[5 : len(logical)-1]}
					if requestType, err := ClassifyTelegram(onWire); err != nil || requestType != RequestIdentification {
						t.Fatalf("a client sent % X (%q, %v)", logical, requestType, err)
					}
				}
				if len(sources) != 2 || sources[0xF7] != contenderTelegramCount || sources[0xF1] != contenderTelegramCount {
					t.Fatalf("requests by initiator = %v; want %d from each of F7 and F1", sources, contenderTelegramCount)
				}
				for index, want := range []string{"0xF7", "0xF1"} {
					got := record.Clients[index]
					if got.Source != want || got.Completed != contenderTelegramCount || got.Error != "" {
						t.Fatalf("client %d record = %+v", index, got)
					}
				}
			})
		}
	}
}

func TestEscapeCellNeedsBothWireSymbols(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(*scriptedMux)
		want   string
	}{
		{name: "pairs intact"},
		{name: "sent pair echoed as the logical byte", mutate: func(mux *scriptedMux) { mux.collapseSentPair = true }, want: "for sent 0x00"},
		{name: "response pair delivered as the logical byte", mutate: func(mux *scriptedMux) { mux.collapseResponsePair = true }, want: "invalid escape suffix"},
	} {
		for _, row := range []string{"ENS", "ENH"} {
			tc, row := tc, row
			t.Run(row+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				fixture, mux := newScriptedFixture(t, []string{row + "-AD12"}, nil)
				if tc.mutate != nil {
					tc.mutate(mux)
				}
				var record EscapedReadRecord
				verdict, client := runClientCell(t, fixture, &record)
				assertCellResult(t, verdict, client, tc.want)
				if tc.want != "" {
					return
				}
				requests := mux.completed()
				if len(requests) != 4 || record.Workload.Completed != 4 || len(record.Reads) != 4 {
					t.Fatalf("requests %d, record %+v; want four reads", len(requests), record)
				}
				// Request by request: the escape pair and the logical byte
				// it stands for in the data or in the CRC.
				for index, want := range []struct {
					pair  []byte
					inCRC bool
				}{{[]byte{0xA9, 0x00}, false}, {[]byte{0xA9, 0x01}, false}, {[]byte{0xA9, 0x00}, true}, {[]byte{0xA9, 0x01}, true}} {
					wire := requests[index]
					if want.inCRC {
						if got := wire[len(wire)-2:]; string(got) != string(want.pair) {
							t.Fatalf("read %d wire % X; want the CRC as % X", index+1, wire, want.pair)
						}
						continue
					}
					if !strings.Contains(string(wire[:len(wire)-1]), string(want.pair)) {
						t.Fatalf("read %d wire % X; want % X in the data", index+1, wire, want.pair)
					}
				}
			})
		}
	}
}

// Every initiator and a spread of targets yield four admitted reads with the
// reserved values where the cell needs them. The test varies both addresses
// the request CRC depends on: a workload that ignores the source or the
// target in the CRC search fails it.
func TestEscapedReadWorkloadForEveryInitiatorAndTarget(t *testing.T) {
	t.Parallel()

	reserved := func(value byte) bool { return value == protocol.SymbolEscape || value == protocol.SymbolSyn }
	initiators := 0
	for source := 0; source <= 0xFF; source++ {
		if !protocol.IsInitiatorCapableAddress(byte(source)) {
			continue
		}
		initiators++
		for _, target := range []byte{0x08, 0x15, 0x26, 0x50, 0xEC} {
			telegrams, err := escapedReadWorkload(byte(source), target)
			if err != nil || len(telegrams) != 4 {
				t.Fatalf("%02X->%02X: %d telegrams, %v", source, target, len(telegrams), err)
			}
			for index, telegram := range telegrams {
				if requestType, err := ClassifyTelegram(telegram); err != nil || requestType != RequestB524Read || telegram.Target != target {
					t.Fatalf("%02X->%02X read %d = %+v (%q, %v)", source, target, index, telegram, requestType, err)
				}
				data := 0
				for _, value := range telegram.Data {
					if reserved(value) {
						data++
					}
				}
				crc := requestCRC(byte(source), telegram)
				wantData, wantCRC := 0, byte(0)
				switch index {
				case 0, 1:
					wantData = 1
				case 2:
					wantCRC = protocol.SymbolEscape
				case 3:
					wantCRC = protocol.SymbolSyn
				}
				if data != wantData || (wantCRC != 0 && crc != wantCRC) {
					t.Fatalf("%02X->%02X read %d: data % X, CRC %02X", source, target, index, telegram.Data, crc)
				}
			}
			if telegrams[0].Data[4] != protocol.SymbolEscape || telegrams[1].Data[4] != protocol.SymbolSyn {
				t.Fatalf("%02X->%02X data reads % X and % X", source, target, telegrams[0].Data, telegrams[1].Data)
			}
		}
	}
	if initiators != 25 {
		t.Fatalf("varied %d initiators; want 25", initiators)
	}
}

func TestListenCommandsStayOutOfTheWorkloadGuard(t *testing.T) {
	t.Parallel()

	for _, command := range []string{ebusdGrabStart, ebusdGrabResult} {
		if err := CheckEbusdListenCommand(command); err != nil {
			t.Fatalf("%q refused: %v", command, err)
		}
		if err := CheckEbusdCommand(command); !errors.Is(err, ErrWriteGuardRefused) {
			t.Fatalf("the workload guard admits %q (err %v)", command, err)
		}
	}
	for _, command := range []string{"", "grab stop", "grab result", "grab result all ", "grab\nwrite", "state", "scan 15", "hex 15070400", "write -c x y 1"} {
		if err := CheckEbusdListenCommand(command); !errors.Is(err, ErrWriteGuardRefused) {
			t.Fatalf("listen guard admits %q (err %v)", command, err)
		}
	}
}

// Each field of a grab entry decides whether and how much it counts.
func TestGrabbedBroadcastCount(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		line string
		want uint64
	}{
		{"10fe07000201 = 3", 3},
		{"10FE07000201 = 3: broadcast datetime", 3},
		{"31fe07000201 = 12", 12},
		{"10fe07000299 = 3", 3},
		{"1015070400 / 01aa = 3", 0},
		{"1008b5110101 = 3: fe = 4", 0},
		{"10fe07000201", 0},
		{"10fe07000201 = none", 0},
		{"10fe0700 = 3", 0},
		{"not-hex = 3", 0},
		{" = 3", 0},
		{"grab started", 0},
	} {
		if got := grabbedBroadcasts([]string{tc.line}); got != tc.want {
			t.Errorf("%q counts %d; want %d", tc.line, got, tc.want)
		}
	}
	if got := grabbedBroadcasts([]string{"10fe07000201 = 3", "10fe07040101 = 4"}); got != 7 {
		t.Errorf("two entries count %d; want 7", got)
	}
}

// The dry run lists the six cells as executable.
func TestDryRunListsTheRawSymbolCellsAsExecutable(t *testing.T) {
	t.Parallel()

	outputDir := filepath.Join(t.TempDir(), "results")
	ids := []string{"ENS-AD05", "ENS-AD08", "ENS-AD12", "ENH-AD05", "ENH-AD08", "ENH-AD12"}
	verdicts, err := runV2DryRun(t, outputDir, v2Invocation{
		cases: ids, session: "session-a", candidate: "candidate-a", target: "local", setup: "setup-a",
	})
	if err != nil || len(verdicts) != len(ids) {
		t.Fatalf("dry run: %d verdicts, %v", len(verdicts), err)
	}
	for _, verdict := range verdicts {
		if verdict.Status != actualStatusPlanned || verdict.PlannedReason != "" || verdict.InfraReason != "" {
			t.Fatalf("%s verdict = %+v; want an executable cell", verdict.CaseID, verdict)
		}
		log, err := os.ReadFile(filepath.Join(outputDir, verdict.CaseID, "logs", "runner.log"))
		if err != nil {
			t.Fatalf("read log: %v", err)
		}
		if !strings.Contains(string(log), "client workload: "+verdict.NorthboundClient) || strings.Contains(string(log), "reserved") {
			t.Fatalf("%s log = %q", verdict.CaseID, log)
		}
	}
}
