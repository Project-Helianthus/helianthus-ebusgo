package adaptermux

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// scriptedAdapter accepts any number of connections. It closes the first
// refuse of them before answering, and answers INIT and INFO on the others.
type scriptedAdapter struct {
	addr     string
	refuse   atomic.Int32
	accepted chan net.Conn
}

func newScriptedAdapter(t *testing.T) *scriptedAdapter {
	t.Helper()
	listener := listenForGenerationTest(t)
	a := &scriptedAdapter{addr: listener.Addr().String(), accepted: make(chan net.Conn, 8)}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if a.refuse.Add(-1) >= 0 {
				_ = conn.Close()
				continue
			}
			t.Cleanup(func() { _ = conn.Close() })
			for _, reply := range [][2]byte{
				transport.EncodeENH(transport.ENHResResetted, 1),
				transport.EncodeENH(transport.ENHResInfo, 0),
			} {
				var request [2]byte
				if _, err := io.ReadFull(conn, request[:]); err != nil {
					return
				}
				if _, err := conn.Write(reply[:]); err != nil {
					return
				}
			}
			a.accepted <- conn
		}
	}()
	return a
}

func (a *scriptedAdapter) next(t *testing.T) net.Conn {
	t.Helper()
	select {
	case conn := <-a.accepted:
		return conn
	case <-time.After(10 * time.Second):
		t.Fatal("adapter got no connection")
		return nil
	}
}

func waitCounters(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func assertDiscontinuities(t *testing.T, m *Mux, want map[string]uint64) {
	t.Helper()
	if got := m.ActiveTxnSnapshot().SessionDiscontinuities; !maps.Equal(got, want) {
		t.Fatalf("discontinuities = %v, want %v", got, want)
	}
}

func sessionLabel(s *respSess) string { return fmt.Sprint(s.id) }

func TestCounterSessionDiscontinuitiesAndReconnectInPlace(t *testing.T) {
	adapter := newScriptedAdapter(t)
	m := New(Config{
		Protocol: "enh", Network: "tcp", Address: adapter.addr,
		ReconnectInitialDelay: 5 * time.Millisecond,
		ReconnectMaxDelay:     5 * time.Millisecond,
		Logger:                log.New(io.Discard, "", 0),
	})
	m.PassiveTransport()
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeOrLog(t, m, "mux") })
	conn := adapter.next(t)

	idle, bidding := addRespSession(t, m), addRespSession(t, m)
	// A queued START makes this session receive RESETTED for its failed bid
	// as well as for the interruption. That is still one boundary.
	start := transport.EncodeENH(transport.ENHReqStart, 0x31)
	bidding.write(t, start[:])
	waitCounters(t, "queued START", m.arb.hasPending)

	assertDiscontinuities(t, m, map[string]uint64{"gateway": 0, "passive": 0, sessionLabel(idle): 0, sessionLabel(bidding): 0})
	if got := m.ActiveTxnSnapshot().UpstreamReconnects; got != 0 {
		t.Fatalf("reconnects before the interruption = %d", got)
	}

	adapter.refuse.Store(1) // the first attempt fails and is not counted
	_ = conn.Close()
	adapter.next(t)

	resetted := transport.EncodeENH(transport.ENHResResetted, 1)
	waitCounters(t, "RESETTED at the sessions", func() bool {
		return bytes.Count(idle.bytes(), resetted[:]) == 1 && bytes.Count(bidding.bytes(), resetted[:]) == 2
	})
	want := map[string]uint64{"gateway": 1, "passive": 1, sessionLabel(idle): 1, sessionLabel(bidding): 1}
	waitCounters(t, "boundaries", func() bool {
		return maps.Equal(m.ActiveTxnSnapshot().SessionDiscontinuities, want)
	})
	if got := m.ActiveTxnSnapshot().UpstreamReconnects; got != 1 {
		t.Fatalf("reconnects = %d, want 1", got)
	}
	if adapter.refuse.Load() >= 0 {
		t.Fatal("the failed attempt did not happen")
	}

	late := addRespSession(t, m)
	want[sessionLabel(late)] = 0
	assertDiscontinuities(t, m, want)

	// A closed session's entry goes away.
	m.RemoveSession(idle.id)
	delete(want, sessionLabel(idle))
	assertDiscontinuities(t, m, want)
}

func TestCounterSessionDiscontinuitiesOnAdapterReset(t *testing.T) {
	m, mock, _, cleanup := newP3TestMux(t)
	defer cleanup()
	m.PassiveTransport()
	sess := addRespSession(t, m)

	mock.eventCh <- transport.StreamEvent{Kind: transport.StreamEventReset}
	want := map[string]uint64{"gateway": 1, "passive": 1, sessionLabel(sess): 1}
	waitCounters(t, "boundaries", func() bool {
		return maps.Equal(m.ActiveTxnSnapshot().SessionDiscontinuities, want)
	})
	if got := m.ActiveTxnSnapshot().UpstreamReconnects; got != 0 {
		t.Fatalf("an adapter reset counted %d reconnects", got)
	}
}

func TestCounterPassiveBoundaryNeedsDelivery(t *testing.T) {
	m := newRespMux(t, rawOnly{})
	if _, ok := m.ActiveTxnSnapshot().SessionDiscontinuities[SessionLabelPassive]; ok {
		t.Fatal("passive entry without a passive consumer")
	}
	m.PassiveTransport() // nobody reads it
	for range passiveTransportBuffer {
		m.emitPassive(PassiveEvent{Kind: PassiveEventSymbol, Symbol: 0x10})
	}
	m.handleReset()
	assertDiscontinuities(t, m, map[string]uint64{"gateway": 1, "passive": 0})
}

func TestCounterReconnectsAcrossReplacement(t *testing.T) {
	var carry Carry
	addr, server := serveGenerationAdapter(t)
	settings := AdapterDirectSettings{Protocol: "adapter-direct", Address: addr, Carry: &carry, BroadcastListen: true}
	first, closeFirst := openGenerationForTest(t, &settings)
	sess := addRespSession(t, first)

	if err := server().Close(); err != nil {
		t.Fatal(err)
	}
	requireGenerationLoss(t, first, transport.LossTriggerAdapterConnectionLost)
	assertDiscontinuities(t, first, map[string]uint64{"gateway": 1, "passive": 1, sessionLabel(sess): 1})

	total := func(current ActiveTxnSnapshot, reconnects uint64, boundaries map[string]uint64) {
		t.Helper()
		got, _ := carry.DiagSnapshot(current)
		if got.UpstreamReconnects != reconnects || !maps.Equal(got.SessionDiscontinuities, boundaries) {
			t.Fatalf("reconnects = %d, discontinuities = %v, want %d, %v", got.UpstreamReconnects, got.SessionDiscontinuities, reconnects, boundaries)
		}
	}
	total(first.ActiveTxnSnapshot(), 0, map[string]uint64{"gateway": 1, "passive": 1, sessionLabel(sess): 1})
	if err := closeFirst(); err != nil {
		t.Fatal(err)
	}
	fixed := map[string]uint64{"gateway": 1, "passive": 1}
	total(ActiveTxnSnapshot{}, 0, fixed)

	// Failed attempts: no adapter, then a failure after the mux connected.
	closed := listenForGenerationTest(t)
	settings.Address = closed.Addr().String()
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := OpenAdapterDirect(context.Background(), &settings); err == nil {
		t.Fatal("open without an adapter succeeded")
	}
	total(ActiveTxnSnapshot{}, 0, fixed)
	settings.Address, _ = serveGenerationAdapter(t)
	settings.ProxyListenAddr = listenForGenerationTest(t).Addr().String()
	if _, _, _, err := OpenAdapterDirect(context.Background(), &settings); err == nil {
		t.Fatal("open with an occupied proxy listener succeeded")
	}
	total(ActiveTxnSnapshot{}, 0, fixed)

	settings.ProxyListenAddr = ""
	settings.Address, _ = serveGenerationAdapter(t)
	second, closeSecond := openGenerationForTest(t, &settings)
	total(second.ActiveTxnSnapshot(), 1, fixed)
	next := addRespSession(t, second)
	if next.id == sess.id {
		t.Fatalf("replacement reused session number %d", sess.id)
	}
	total(second.ActiveTxnSnapshot(), 1, map[string]uint64{"gateway": 1, "passive": 1, sessionLabel(next): 0})

	// A replacement that no loss asked for is not a reconnect.
	if err := closeSecond(); err != nil {
		t.Fatal(err)
	}
	settings.Address, _ = serveGenerationAdapter(t)
	third, _ := openGenerationForTest(t, &settings)
	total(third.ActiveTxnSnapshot(), 1, fixed)
}

// bidRounds drives selections through the read loop of a scripted adapter.
type bidRounds struct {
	m      *Mux
	mock   *p3MockTransport
	starts int
}

func (r *bidRounds) syn() {
	r.mock.eventCh <- transport.StreamEvent{Kind: transport.StreamEventByte, Byte: protocol.SymbolSyn}
}

func (r *bidRounds) awaitStart(t *testing.T) {
	t.Helper()
	r.starts++
	waitCounters(t, "RequestStart", func() bool { return len(r.mock.getStartRequests()) == r.starts })
}

// lose ends the START in flight with FAILED and waits for its waiter.
func (r *bidRounds) lose(t *testing.T, waiter <-chan startResult) {
	t.Helper()
	r.mock.eventCh <- transport.StreamEvent{Kind: transport.StreamEventFailed, Data: 0x03}
	awaitStartResult(t, waiter)
}

func awaitStartResult(t *testing.T, waiter <-chan startResult) startResult {
	t.Helper()
	select {
	case result := <-waiter:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("no START result")
		return startResult{}
	}
}

func TestCounterContendedSelections(t *testing.T) {
	m, mock, _, cleanup := newP3TestMux(t)
	defer cleanup()
	rounds := &bidRounds{m: m, mock: mock}
	a, b := addRespSession(t, m), addRespSession(t, m)

	type bid struct {
		session   uint64
		initiator byte
	}
	round := func(winner int, bids ...bid) {
		t.Helper()
		waiters := make([]<-chan startResult, len(bids))
		for i, one := range bids {
			waiters[i] = m.requestStartForSession(one.session, one.initiator)
		}
		rounds.syn()
		rounds.awaitStart(t)
		rounds.lose(t, waiters[winner])
	}
	gw := gatewaySessionID
	round(1, bid{gw, 0x31}, bid{a.id, 0x10})                  // external wins
	round(1, bid{gw, 0x31}, bid{a.id, 0x10})                  // external wins
	round(0, bid{gw, 0x10}, bid{a.id, 0x31}, bid{b.id, 0x71}) // gateway wins once over two
	round(0, bid{a.id, 0x10}, bid{b.id, 0x31})                // external against external
	round(0, bid{gw, 0x31})
	round(0, bid{a.id, 0x31})

	got := m.ActiveTxnSnapshot()
	if got.ContendedSelectionsGatewayWon != 1 || got.ContendedSelectionsExternalWon != 2 {
		t.Fatalf("contended gateway/external = %d/%d, want 1/2", got.ContendedSelectionsGatewayWon, got.ContendedSelectionsExternalWon)
	}
}

func TestCounterRetainedBids(t *testing.T) {
	m, mock, _, cleanup := newP3TestMux(t)
	defer cleanup()
	rounds := &bidRounds{m: m, mock: mock}
	front, late := addRespSession(t, m), addRespSession(t, m)

	assertRetained := func(granted, notGranted uint64) {
		t.Helper()
		got := m.ActiveTxnSnapshot()
		if got.RetainedBidsGranted != granted || got.RetainedBidsNotGranted != notGranted {
			t.Fatalf("retained granted/not = %d/%d, want %d/%d", got.RetainedBidsGranted, got.RetainedBidsNotGranted, granted, notGranted)
		}
	}
	// retain queues a bid after the observed SYN, so the selection at that
	// SYN grants the front bid and keeps this one. The front bid then loses
	// on the wire, which frees the START slot.
	retain := func(session uint64, initiator byte) <-chan startResult {
		t.Helper()
		first := m.requestStartForSession(front.id, 0x10)
		bids := m.arb.snapshotBids()
		kept := m.requestStartForSession(session, initiator)
		m.onLogicalReceivedForBids(protocol.SymbolSyn, false, false, bids)
		rounds.awaitStart(t)
		rounds.lose(t, first)
		return kept
	}

	// Granted.
	kept := retain(gatewaySessionID, 0x31)
	assertRetained(0, 0)
	rounds.syn()
	rounds.awaitStart(t)
	mock.eventCh <- transport.StreamEvent{Kind: transport.StreamEventStarted, Data: 0x31}
	if !awaitStartResult(t, kept).granted {
		t.Fatal("retained bid was not granted")
	}
	assertRetained(1, 0)
	m.stateMu.Lock()
	m.arb.releaseOwnership(gatewaySessionID)
	m.stateMu.Unlock()

	// Selected, then lost on the wire.
	kept = retain(late.id, 0x31)
	rounds.syn()
	rounds.awaitStart(t)
	assertRetained(1, 0) // still in flight
	rounds.lose(t, kept)
	assertRetained(1, 1)

	// Lost the next selection.
	kept = retain(late.id, 0x31)
	winner := m.requestStartForSession(front.id, 0x10)
	rounds.syn()
	rounds.awaitStart(t)
	awaitStartResult(t, kept)
	assertRetained(1, 2)
	rounds.lose(t, winner)

	// Withdrawn by its client.
	retain(late.id, 0x31)
	m.arb.cancelStart(late.id)
	assertRetained(1, 3)

	// Replaced by another source address; the replacement is not retained.
	retain(late.id, 0x31)
	m.requestStartForSession(late.id, 0x71)
	assertRetained(1, 4)
	m.arb.cancelStart(late.id)
	assertRetained(1, 4)

	// Replaced while its START is in flight.
	retain(late.id, 0x31)
	rounds.syn()
	rounds.awaitStart(t)
	m.requestStartForSession(late.id, 0x71)
	assertRetained(1, 5)
	m.arb.cancelStart(late.id)
	m.cancelPendingStart(late.id)
	// The adapter's late answer to the withdrawn START is absorbed.
	mock.eventCh <- transport.StreamEvent{Kind: transport.StreamEventFailed, Data: 0x03}
	waitCounters(t, "absorbed answer", func() bool {
		m.stateMu.Lock()
		defer m.stateMu.Unlock()
		return m.pendingStartAbsorb == 0
	})

	// Expired while still queued.
	kept = retain(gatewaySessionID, 0x31)
	m.expireGatewayAdmission(kept)
	assertRetained(1, 6)

	// Failed by an adapter reset, as gateway bid and as external bid.
	retain(gatewaySessionID, 0x31)
	m.handleReset()
	assertRetained(1, 7)
	retain(late.id, 0x31)
	m.handleReset()
	assertRetained(1, 8)
}

func TestCounterStartHandoffs(t *testing.T) {
	m, mock, _, cleanup := newP3TestMux(t)
	defer cleanup()
	rounds := &bidRounds{m: m, mock: mock}
	sess := addRespSession(t, m)

	// Queued and never written.
	m.requestStartForSession(gatewaySessionID, 0x31)
	m.requestStartForSession(sess.id, 0x10)
	m.arb.cancelStart(sess.id)
	m.arb.cancelStart(gatewaySessionID)
	m.requestStartForSession(sess.id, 0x71)
	if got := m.ActiveTxnSnapshot().StartHandoffs; got != nil {
		t.Fatalf("hand-offs of queued bids = %v", got)
	}
	m.arb.cancelStart(sess.id)

	for _, bid := range []struct {
		session   uint64
		initiator byte
	}{{gatewaySessionID, 0x31}, {sess.id, 0x10}, {gatewaySessionID, 0x31}} {
		waiter := m.requestStartForSession(bid.session, bid.initiator)
		rounds.syn()
		rounds.awaitStart(t)
		rounds.lose(t, waiter)
	}
	if got, want := m.ActiveTxnSnapshot().StartHandoffs, (map[byte]uint64{0x31: 2, 0x10: 1}); !maps.Equal(got, want) {
		t.Fatalf("hand-offs = %v, want %v", got, want)
	}
}

type refusedStart struct{ rawOnly }

func (refusedStart) RequestStart(byte) error { return ebuserrors.ErrTransportClosed }

type blockingOutcome struct{ err error }

func (blockingOutcome) ReadByte() (byte, error)       { return 0, io.EOF }
func (blockingOutcome) Write(p []byte) (int, error)   { return len(p), nil }
func (blockingOutcome) Close() error                  { return nil }
func (b blockingOutcome) StartArbitration(byte) error { return b.err }

func TestCounterStartHandoffsByStartOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		up      transport.RawTransport
		written uint64
	}{
		{"request write failed", refusedStart{}, 0},
		{"blocking granted", blockingOutcome{}, 1},
		{"blocking lost", blockingOutcome{ebuserrors.ErrBusCollision}, 1},
		{"blocking host error", blockingOutcome{ebuserrors.ErrAdapterHostError}, 1},
		{"blocking reset", blockingOutcome{ebuserrors.ErrAdapterReset}, 1},
		{"blocking closed", blockingOutcome{ebuserrors.ErrTransportClosed}, 0},
		{"blocking timeout", blockingOutcome{ebuserrors.ErrTimeout}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newRespMux(t, tc.up)
			waiter := m.requestStartForSession(gatewaySessionID, 0x31)
			m.tryGrantAndStart()
			awaitStartResult(t, waiter)
			m.wg.Wait()
			if got := m.ActiveTxnSnapshot().StartHandoffs[0x31]; got != tc.written {
				t.Fatalf("hand-offs = %d, want %d", got, tc.written)
			}
		})
	}
}

func TestCounterResponderEventsSurviveRetirement(t *testing.T) {
	var carry Carry
	m := newRespMux(t, &respUp{})
	sess := addRespSession(t, m)
	var commands []byte
	for range 3 {
		commands = append(commands, enhCmd(extNibbleStage, 0x01)...) // no slot: stage_discard
	}
	for range 2 {
		commands = append(commands, enhCmd(extNibbleBegin, 1)...) // no slot: stale
	}
	sess.write(t, commands)
	m.responder.mu.Lock()
	m.responder.window = true
	m.responder.mu.Unlock()
	sess.write(t, []byte{0x05}) // SEND while a local answer owns the wire

	want := ResponderDiag{StageDiscard: 3, Stale: 2, WindowSend: 1}
	waitCounters(t, "responder events", func() bool { return m.ActiveTxnSnapshot().Responder == want })

	carry.Retire(m)
	replacement := newRespMux(t, &respUp{})
	got, _ := carry.DiagSnapshot(replacement.ActiveTxnSnapshot())
	if got.Responder != want {
		t.Fatalf("after retirement = %+v, want %+v", got.Responder, want)
	}
}

// Every field and key of the carried counters has its own value, so a total
// that Carry drops, swaps or maxes instead of adding shows.
func TestCarryCountersDoNotGoDownAtRetirement(t *testing.T) {
	counters := func(scale uint64, session string) ActiveTxnSnapshot {
		return ActiveTxnSnapshot{
			SessionDiscontinuities:         map[string]uint64{"gateway": 1 * scale, "passive": 2 * scale, session: 3 * scale},
			UpstreamReconnects:             4 * scale,
			ContendedSelectionsGatewayWon:  5 * scale,
			ContendedSelectionsExternalWon: 6 * scale,
			RetainedBidsGranted:            7 * scale,
			RetainedBidsNotGranted:         8 * scale,
			StartHandoffs:                  map[byte]uint64{0x10: 9 * scale, 0x31: 10 * scale},
			Responder: ResponderDiag{
				Late: 11 * scale, StageDiscard: 12 * scale, Stale: 13 * scale, WindowSend: 14 * scale,
				Nack: 15 * scale, Retransmit: 16 * scale, Competing: 17 * scale,
			},
		}
	}
	assert := func(got, want ActiveTxnSnapshot) {
		t.Helper()
		want.InactiveReasonCounts = got.InactiveReasonCounts
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("totals = %+v\nwant %+v", got, want)
		}
	}
	retired := func(scale uint64) ActiveTxnSnapshot {
		s := counters(scale, "")
		delete(s.SessionDiscontinuities, "")
		return s
	}

	var carry Carry
	got, _ := carry.DiagSnapshot(counters(1, "1"))
	assert(got, counters(1, "1"))
	carry.Retire(carryTestClassifier{snapshot: counters(1, "1")})
	got, _ = carry.DiagSnapshot(ActiveTxnSnapshot{})
	assert(got, retired(1))

	// The next generation starts at zero and then counts again.
	got, _ = carry.DiagSnapshot(ActiveTxnSnapshot{SessionDiscontinuities: map[string]uint64{"gateway": 0, "passive": 0}})
	assert(got, retired(1))
	want := retired(3)
	want.SessionDiscontinuities["2"] = 6
	got, _ = carry.DiagSnapshot(counters(2, "2"))
	assert(got, want)
	got.StartHandoffs[0x10] = 1000 // the result is a copy
	got, _ = carry.DiagSnapshot(counters(2, "2"))
	assert(got, want)

	// A retirement that reads less than was already reported keeps the floor.
	carry.Retire(carryTestClassifier{})
	got, _ = carry.DiagSnapshot(ActiveTxnSnapshot{})
	assert(got, retired(3))

	// A live snapshot read before a retirement is not added twice.
	readAt := carry.Generation()
	carry.Retire(carryTestClassifier{snapshot: counters(3, "3")})
	got, _ = carry.DiagSnapshotAt(counters(3, "3"), readAt)
	assert(got, retired(4))
}
