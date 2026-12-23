package adaptermux

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// testWriter adapts testing.T to io.Writer for log output.
type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.t.Log(string(p))
	return len(p), nil
}

// testLogger returns a logger that writes to the test log.
func testLogger(t *testing.T) *log.Logger {
	t.Helper()
	return log.New(testWriter{t}, "", 0)
}

// errUnsupportedInfoID is returned by mock transports for INFO IDs
// that the mock doesn't have a response for, matching real adapter
// behavior for unsupported IDs. Distinct from errNotConnected which
// represents a transport-level failure.
var errUnsupportedInfoID = errors.New("mock: unsupported INFO ID")

// mockInfoTransport is a minimal RawTransport that also implements
// InfoRequester for testing the INFO cache without a real adapter.
type mockInfoTransport struct {
	responses map[transport.AdapterInfoID][]byte
	errors    map[transport.AdapterInfoID]error
	onRequest func(transport.AdapterInfoID)
	mu        sync.Mutex
	calls     []transport.AdapterInfoID // records RequestInfo calls
}

func (m *mockInfoTransport) ReadByte() (byte, error)       { return 0, nil }
func (m *mockInfoTransport) Write(_ []byte) (int, error)   { return 0, nil }
func (m *mockInfoTransport) Close() error                  { return nil }
func (m *mockInfoTransport) StartArbitration(_ byte) error { return nil }

func (m *mockInfoTransport) RequestInfo(id transport.AdapterInfoID) ([]byte, error) {
	m.mu.Lock()
	m.calls = append(m.calls, id)
	m.mu.Unlock()
	if m.onRequest != nil {
		m.onRequest(id)
	}

	if err, ok := m.errors[id]; ok {
		return nil, err
	}
	data, ok := m.responses[id]
	if !ok {
		// Real adapters return an error for unsupported INFO IDs.
		return nil, errUnsupportedInfoID
	}
	return data, nil
}

// mockNoInfoTransport is a RawTransport that does NOT implement
// InfoRequester — used to verify graceful fallback.
type mockNoInfoTransport struct{}

func (m *mockNoInfoTransport) ReadByte() (byte, error)       { return 0, nil }
func (m *mockNoInfoTransport) Write(_ []byte) (int, error)   { return 0, nil }
func (m *mockNoInfoTransport) Close() error                  { return nil }
func (m *mockNoInfoTransport) StartArbitration(_ byte) error { return nil }

// mockArbitrationTransport is a RawTransport that also implements
// ArbitrationSendsSource for testing the active path delegation.
type mockArbitrationTransport struct {
	mockNoInfoTransport
	sendsSource bool
}

func (m *mockArbitrationTransport) ArbitrationSendsSource() bool {
	return m.sendsSource
}

func TestPopulateInfoCache(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockInfoTransport{
		responses: map[transport.AdapterInfoID][]byte{
			transport.AdapterInfoVersion:      {0x23, 0x01, 0x84, 0x19, 0x3b},
			transport.AdapterInfoHardwareID:   {0x10, 0x20, 0x30},
			transport.AdapterInfoHardwareConf: {0x05},
			transport.AdapterInfoResetInfo:    {0x04, 0x02},
			transport.AdapterInfoTemperature:  {0x1C},
			transport.AdapterInfoSupplyVolt:   {0x13, 0x88},
			transport.AdapterInfoBusVoltage:   {0x18, 0x10},
			transport.AdapterInfoWiFiRSSI:     {0xE0},
		},
	}

	if err := mux.populateInfoCache(tr); err != nil {
		t.Fatalf("populateInfoCache() error = %v", err)
	}

	mux.infoCacheMu.RLock()
	defer mux.infoCacheMu.RUnlock()

	// Startup cache now warms identity/config plus the first telemetry
	// sample before exposing the transport. This version response is
	// 5-byte Ethernet (checksum, no bootloader, no WiFi), so reset_info
	// and wifi_rssi are both gated out.
	if len(mux.infoCache) != 6 {
		t.Fatalf("infoCache has %d entries, want 6 (version + 0x02/0x01/0x03/0x04/0x05)", len(mux.infoCache))
	}

	// Verify version was cached correctly.
	if got := mux.infoCache[transport.AdapterInfoVersion]; len(got) != 5 || got[0] != 0x23 || got[1] != 0x01 {
		t.Fatalf("version cache = %v, want 5-byte version payload", got)
	}

	// Verify hardware ID was cached.
	if got := mux.infoCache[transport.AdapterInfoHardwareID]; len(got) != 3 {
		t.Fatalf("hardware ID cache = %v, want 3 bytes", got)
	}

	// Telemetry IDs 0x03/0x04/0x05 are now primed during startup.
	if _, ok := mux.infoCache[transport.AdapterInfoTemperature]; !ok {
		t.Fatal("AdapterInfoTemperature should be in startup cache")
	}
	if _, ok := mux.infoCache[transport.AdapterInfoSupplyVolt]; !ok {
		t.Fatal("AdapterInfoSupplyVolt should be in startup cache")
	}
	if _, ok := mux.infoCache[transport.AdapterInfoBusVoltage]; !ok {
		t.Fatal("AdapterInfoBusVoltage should be in startup cache")
	}
	if _, ok := mux.infoCache[transport.AdapterInfoResetInfo]; ok {
		t.Fatal("AdapterInfoResetInfo should not be in startup cache without bootloader support")
	}
	if _, ok := mux.infoCache[transport.AdapterInfoWiFiRSSI]; ok {
		t.Fatal("AdapterInfoWiFiRSSI should not be in startup cache without checksum+WiFi support")
	}
}

func TestPopulateInfoCache_GatesQueriesByVersionCapabilities(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockInfoTransport{
		responses: map[transport.AdapterInfoID][]byte{
			transport.AdapterInfoVersion:      {0x23, 0x01},
			transport.AdapterInfoHardwareID:   {0x10},
			transport.AdapterInfoHardwareConf: {0x20},
			transport.AdapterInfoTemperature:  {0x00, 0x1C},
			transport.AdapterInfoSupplyVolt:   {0x13, 0x88},
			transport.AdapterInfoBusVoltage:   {0x18, 0x10},
			transport.AdapterInfoResetInfo:    {0x04, 0x02},
			transport.AdapterInfoWiFiRSSI:     {0xE0},
		},
	}

	if err := mux.populateInfoCache(tr); err != nil {
		t.Fatalf("populateInfoCache() error = %v", err)
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()

	wantCalls := []transport.AdapterInfoID{
		transport.AdapterInfoVersion,
		transport.AdapterInfoHardwareConf,
		transport.AdapterInfoHardwareID,
		transport.AdapterInfoTemperature,
		transport.AdapterInfoSupplyVolt,
		transport.AdapterInfoBusVoltage,
	}
	if len(tr.calls) != len(wantCalls) {
		t.Fatalf("RequestInfo calls = %v, want %v", tr.calls, wantCalls)
	}
	for i := range wantCalls {
		if tr.calls[i] != wantCalls[i] {
			t.Fatalf("RequestInfo calls = %v, want %v", tr.calls, wantCalls)
		}
	}
}

func TestPopulateInfoCache_NoInfoSupport_CachesVersionOnly(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockInfoTransport{
		responses: map[transport.AdapterInfoID][]byte{
			transport.AdapterInfoVersion:    {0x23, 0x00},
			transport.AdapterInfoHardwareID: {0x10},
		},
	}

	if err := mux.populateInfoCache(tr); err != nil {
		t.Fatalf("populateInfoCache() error = %v", err)
	}

	mux.infoCacheMu.RLock()
	defer mux.infoCacheMu.RUnlock()

	if len(mux.infoCache) != 1 {
		t.Fatalf("infoCache has %d entries, want 1 (version only)", len(mux.infoCache))
	}
	if _, ok := mux.infoCache[transport.AdapterInfoVersion]; !ok {
		t.Fatal("AdapterInfoVersion should be cached")
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.calls) != 1 || tr.calls[0] != transport.AdapterInfoVersion {
		t.Fatalf("RequestInfo calls = %v, want [version]", tr.calls)
	}
}

func TestPopulateInfoCache_CachesResetInfoWhenBootloaderSupported(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockInfoTransport{
		responses: map[transport.AdapterInfoID][]byte{
			transport.AdapterInfoVersion:      {0x23, 0x01, 0x84, 0x19, 0x3b, 0x11, 0x84, 0x7f},
			transport.AdapterInfoHardwareID:   {0x10},
			transport.AdapterInfoHardwareConf: {0x20},
			transport.AdapterInfoResetInfo:    {0x04, 0x02},
			transport.AdapterInfoWiFiRSSI:     {0xE0},
		},
	}

	if err := mux.populateInfoCache(tr); err != nil {
		t.Fatalf("populateInfoCache() error = %v", err)
	}

	mux.infoCacheMu.RLock()
	defer mux.infoCacheMu.RUnlock()

	if _, ok := mux.infoCache[transport.AdapterInfoResetInfo]; !ok {
		t.Fatal("AdapterInfoResetInfo should be cached when bootloader support is advertised")
	}
	if _, ok := mux.infoCache[transport.AdapterInfoWiFiRSSI]; ok {
		t.Fatal("AdapterInfoWiFiRSSI should remain out of startup cache")
	}
}

func TestPopulateInfoCache_NoInfoRequester(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockNoInfoTransport{}
	if err := mux.populateInfoCache(tr); err != nil {
		t.Fatalf("populateInfoCache() error = %v", err)
	}

	mux.infoCacheMu.RLock()
	defer mux.infoCacheMu.RUnlock()

	if len(mux.infoCache) != 0 {
		t.Fatalf("infoCache has %d entries, want 0 (transport doesn't support INFO)", len(mux.infoCache))
	}
}

func TestPopulateInfoCache_VersionFails_SkipsAll(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockInfoTransport{
		responses: map[transport.AdapterInfoID][]byte{
			// HardwareID is present but should NOT be cached when version fails.
			transport.AdapterInfoHardwareID: {0xAA},
		},
		errors: map[transport.AdapterInfoID]error{
			transport.AdapterInfoVersion: errUnsupportedInfoID, // simulate version failure
		},
	}

	if err := mux.populateInfoCache(tr); err != nil {
		t.Fatalf("populateInfoCache() error = %v", err)
	}

	mux.infoCacheMu.RLock()
	defer mux.infoCacheMu.RUnlock()

	// When version query fails with an error, the entire cache
	// population is skipped — adapter does not support INFO.
	if len(mux.infoCache) != 0 {
		t.Fatalf("infoCache has %d entries, want 0 (version failed = skip all)", len(mux.infoCache))
	}
}

func TestPopulateInfoCache_ContextCanceledDuringPacingReturnsError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mux := &Mux{
		logger:    testLogger(t),
		ctx:       ctx,
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	tr := &mockInfoTransport{
		responses: map[transport.AdapterInfoID][]byte{
			transport.AdapterInfoVersion:    {0x23, 0x01, 0x84, 0x19, 0x3b},
			transport.AdapterInfoHardwareID: {0x10, 0x20, 0x30},
		},
		errors: map[transport.AdapterInfoID]error{
			transport.AdapterInfoHardwareConf: errors.New("transient INFO reject"),
		},
		onRequest: func(id transport.AdapterInfoID) {
			if id == transport.AdapterInfoHardwareConf {
				cancel()
			}
		},
	}

	err := mux.populateInfoCache(tr)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("populateInfoCache() error = %v, want context.Canceled", err)
	}

	mux.infoCacheMu.RLock()
	defer mux.infoCacheMu.RUnlock()
	if _, ok := mux.infoCache[transport.AdapterInfoVersion]; !ok {
		t.Fatal("partial cache should retain AdapterInfoVersion")
	}
	if _, ok := mux.infoCache[transport.AdapterInfoHardwareConf]; ok {
		t.Fatal("partial cache should not retain failed AdapterInfoHardwareConf")
	}
}

func TestCachedInfo_ReturnsCopy(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	// Populate cache manually.
	mux.infoCacheMu.Lock()
	mux.infoCache[transport.AdapterInfoVersion] = []byte{0x23, 0x01}
	mux.infoCacheMu.Unlock()

	data1, err := mux.CachedInfo(transport.AdapterInfoVersion)
	if err != nil {
		t.Fatalf("CachedInfo error: %v", err)
	}

	// Mutate the returned slice.
	data1[0] = 0xFF

	// Fetch again — must not reflect the mutation.
	data2, err := mux.CachedInfo(transport.AdapterInfoVersion)
	if err != nil {
		t.Fatalf("CachedInfo error: %v", err)
	}

	if data2[0] != 0x23 {
		t.Fatalf("CachedInfo returned shared reference: data2[0]=0x%02X, want 0x23", data2[0])
	}
}

func TestCachedInfo_NotAvailable(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	_, err := mux.CachedInfo(transport.AdapterInfoVersion)
	if err == nil {
		t.Fatal("CachedInfo should return error when cache is empty")
	}
}

func TestCachedInfo_IDNotCached(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	mux.infoCacheMu.Lock()
	mux.infoCache[transport.AdapterInfoVersion] = []byte{0x23, 0x01}
	mux.infoCacheMu.Unlock()

	// Use an out-of-range ID that would never be populated.
	_, err := mux.CachedInfo(transport.AdapterInfoID(0x08))
	if err == nil {
		t.Fatal("CachedInfo should return error for uncached ID")
	}
}

func TestActiveTransport_RequestInfo_UsesCache(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}

	// Populate cache.
	mux.infoCacheMu.Lock()
	mux.infoCache[transport.AdapterInfoVersion] = []byte{0x23, 0x01}
	mux.infoCacheMu.Unlock()

	// Set upstream to a transport that does NOT implement InfoRequester.
	// If activeTransport were delegating to upstream, this would fail.
	mux.upstream = &mockNoInfoTransport{}

	at := &activeTransport{mux: mux}

	data, err := at.RequestInfo(transport.AdapterInfoVersion)
	if err != nil {
		t.Fatalf("RequestInfo error: %v", err)
	}
	if len(data) != 2 || data[0] != 0x23 || data[1] != 0x01 {
		t.Fatalf("RequestInfo = %v, want [0x23 0x01]", data)
	}
}

func TestActiveTransport_ArbitrationSendsSource_True(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}
	mux.upstream = &mockArbitrationTransport{sendsSource: true}

	at := &activeTransport{mux: mux}

	if !at.ArbitrationSendsSource() {
		t.Fatal("ArbitrationSendsSource = false, want true")
	}
}

func TestActiveTransport_ArbitrationSendsSource_False(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}
	mux.upstream = &mockArbitrationTransport{sendsSource: false}

	at := &activeTransport{mux: mux}

	if at.ArbitrationSendsSource() {
		t.Fatal("ArbitrationSendsSource = true, want false")
	}
}

func TestActiveTransport_ArbitrationSendsSource_NilUpstream(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}
	mux.upstream = nil

	at := &activeTransport{mux: mux}

	if at.ArbitrationSendsSource() {
		t.Fatal("ArbitrationSendsSource = true with nil upstream, want false")
	}
}

func TestActiveTransport_ArbitrationSendsSource_NoInterface(t *testing.T) {
	mux := &Mux{
		logger:    testLogger(t),
		infoCache: make(map[transport.AdapterInfoID][]byte),
	}
	// Use a transport that does NOT implement ArbitrationSendsSource.
	mux.upstream = &mockNoInfoTransport{}

	at := &activeTransport{mux: mux}

	if at.ArbitrationSendsSource() {
		t.Fatal("ArbitrationSendsSource = true with transport lacking interface, want false")
	}
}

// infoFields are the fields one connection start caches for a version that
// advertises them.
var infoFields = []transport.AdapterInfoID{
	transport.AdapterInfoVersion,
	transport.AdapterInfoHardwareID,
	transport.AdapterInfoHardwareConf,
	transport.AdapterInfoTemperature,
	transport.AdapterInfoSupplyVolt,
	transport.AdapterInfoBusVoltage,
	transport.AdapterInfoResetInfo,
}

// infoValue is the synthetic value of a field in one firmware generation.
func infoValue(id transport.AdapterInfoID, generation byte) []byte {
	if id == transport.AdapterInfoVersion {
		return []byte{0x23 + generation, 0x01, 0x84, 0x19, 0x3b, 0x11, 0x84, 0x7f}
	}
	return []byte{byte(id), generation, 0xA0 + generation}
}

func infoFrames(value []byte) []byte {
	length := transport.EncodeENH(transport.ENHResInfo, byte(len(value)))
	out := append([]byte(nil), length[:]...)
	for _, b := range value {
		frame := transport.EncodeENH(transport.ENHResInfo, b)
		out = append(out, frame[:]...)
	}
	return out
}

func resettedFrame() []byte {
	frame := transport.EncodeENH(transport.ENHResResetted, 1)
	return frame[:]
}

// infoAdapter is a scripted ENH adapter. It answers INIT with RESETTED and
// INFO with the values of its current generation.
type infoAdapter struct {
	addr string

	mu         sync.Mutex
	conn       net.Conn
	generation byte
	inits      int
	requests   map[transport.AdapterInfoID]int
	// hold keeps INFO requests unanswered and reports them on held.
	hold bool
	held chan transport.AdapterInfoID
}

func newInfoAdapter(t *testing.T) *infoAdapter {
	t.Helper()
	listener := listenForGenerationTest(t)
	a := &infoAdapter{
		addr:     listener.Addr().String(),
		requests: map[transport.AdapterInfoID]int{},
		held:     make(chan transport.AdapterInfoID, 16),
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
			a.mu.Lock()
			a.conn = conn
			a.mu.Unlock()
			go a.serve(conn)
		}
	}()
	return a
}

func (a *infoAdapter) serve(conn net.Conn) {
	var parser transport.ENHParser
	for {
		var raw [2]byte
		if _, err := io.ReadFull(conn, raw[:]); err != nil {
			return
		}
		messages, err := parser.Parse(raw[:])
		if err != nil {
			return
		}
		for _, message := range messages {
			// Request opcodes share their values with the reply opcodes.
			a.mu.Lock()
			switch message.Command {
			case transport.ENHReqInit:
				a.inits++
				_, _ = conn.Write(resettedFrame())
			case transport.ENHReqInfo:
				id := transport.AdapterInfoID(message.Data)
				a.requests[id]++
				if a.hold {
					a.held <- id
				} else {
					_, _ = conn.Write(infoFrames(infoValue(id, a.generation)))
				}
			}
			a.mu.Unlock()
		}
	}
}

func (a *infoAdapter) send(t *testing.T, frames ...[]byte) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := a.conn.Write(bytes.Join(frames, nil)); err != nil {
		t.Fatalf("adapter write: %v", err)
	}
}

func (a *infoAdapter) set(generation byte, hold bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.generation, a.hold = generation, hold
}

func (a *infoAdapter) counts() (int, map[transport.AdapterInfoID]int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inits, maps.Clone(a.requests)
}

func (a *infoAdapter) waitHeld(t *testing.T, want transport.AdapterInfoID) {
	t.Helper()
	select {
	case got := <-a.held:
		if got != want {
			t.Fatalf("adapter got INFO 0x%02X, want 0x%02X", byte(got), byte(want))
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("adapter got no INFO 0x%02X", byte(want))
	}
}

// infoClient is an external session that reads the mux's replies in order.
type infoClient struct {
	*respSess
	seen int
}

func (c *infoClient) next(t *testing.T) transport.ENHMessage {
	t.Helper()
	var messages []transport.ENHMessage
	waitCounters(t, "a session frame", func() bool {
		var parser transport.ENHParser
		messages, _ = parser.Parse(c.bytes())
		return len(messages) > c.seen
	})
	c.seen++
	return messages[c.seen-1]
}

func (c *infoClient) request(t *testing.T, id transport.AdapterInfoID) {
	t.Helper()
	frame := transport.EncodeENH(transport.ENHReqInfo, byte(id))
	c.write(t, frame[:])
}

func (c *infoClient) expect(t *testing.T, command transport.ENHCommand) byte {
	t.Helper()
	message := c.next(t)
	if message.Command != command {
		t.Fatalf("session got command %d data 0x%02X, want command %d", message.Command, message.Data, command)
	}
	return message.Data
}

func (c *infoClient) expectInfo(t *testing.T, want []byte) {
	t.Helper()
	got := make([]byte, c.expect(t, transport.ENHResInfo))
	for i := range got {
		got[i] = c.expect(t, transport.ENHResInfo)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("session got INFO %x, want %x", got, want)
	}
}

func startInfoMux(t *testing.T, adapter *infoAdapter, clients int) (*Mux, []*infoClient) {
	t.Helper()
	t.Setenv(infoDelayMSEnv, "0")
	m := New(Config{
		Protocol: "enh", Network: "tcp", Address: adapter.addr,
		ReconnectInitialDelay: 200 * time.Millisecond,
		ReconnectMaxDelay:     200 * time.Millisecond,
		Logger:                log.New(io.Discard, "", 0),
	})
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeOrLog(t, m, "mux") })
	sessions := make([]*infoClient, clients)
	for i := range sessions {
		sessions[i] = &infoClient{respSess: addRespSession(t, m)}
	}
	return m, sessions
}

func requestActiveInfo(m *Mux, id transport.AdapterInfoID) ([]byte, error) {
	return m.ActiveTransport().(transport.InfoRequester).RequestInfo(id)
}

type infoResult struct {
	data []byte
	err  error
}

func requestActiveInfoAsync(m *Mux, id transport.AdapterInfoID) <-chan infoResult {
	result := make(chan infoResult, 1)
	go func() {
		data, err := requestActiveInfo(m, id)
		result <- infoResult{data, err}
	}()
	return result
}

func awaitInfo(t *testing.T, result <-chan infoResult) infoResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("RequestInfo did not return")
		return infoResult{}
	}
}

// resetInfoMux sends RESETTED inside the open connection and waits until every
// session has the boundary.
func resetInfoMux(t *testing.T, adapter *infoAdapter, sessions []*infoClient) {
	t.Helper()
	adapter.send(t, resettedFrame())
	for _, c := range sessions {
		c.expect(t, transport.ENHResResetted)
	}
}

func TestXR_INFO_RESETTED_CachePolicy_Explicit(t *testing.T) {
	adapter := newInfoAdapter(t)
	m, sessions := startInfoMux(t, adapter, 2)

	for _, c := range sessions {
		for _, id := range infoFields {
			c.request(t, id)
			c.expectInfo(t, infoValue(id, 0))
		}
	}
	initsBefore, before := adapter.counts()

	adapter.set(1, false)
	resetInfoMux(t, adapter, sessions)
	for _, id := range infoFields {
		if data, err := m.CachedInfo(id); err == nil {
			t.Fatalf("CachedInfo(0x%02X) after RESETTED = %x", byte(id), data)
		}
	}
	if _, after := adapter.counts(); !maps.Equal(after, before) {
		t.Fatalf("INFO requests without a reader: %v, want %v", after, before)
	}

	// The last field stays unread and must not be requested.
	read, unread := infoFields[:len(infoFields)-1], infoFields[len(infoFields)-1]
	for _, c := range sessions {
		for _, id := range read {
			c.request(t, id)
			c.expectInfo(t, infoValue(id, 1))
		}
	}
	for _, id := range read {
		data, err := requestActiveInfo(m, id)
		if err != nil || !bytes.Equal(data, infoValue(id, 1)) {
			t.Fatalf("RequestInfo(0x%02X) = %x, %v", byte(id), data, err)
		}
	}

	inits, after := adapter.counts()
	for _, id := range read {
		if got := after[id] - before[id]; got != 1 {
			t.Errorf("INFO 0x%02X requests after RESETTED = %d, want 1", byte(id), got)
		}
	}
	if got := after[unread] - before[unread]; got != 0 {
		t.Errorf("unread INFO 0x%02X requested %d times", byte(unread), got)
	}
	if inits != initsBefore || inits != 1 {
		t.Errorf("INIT count = %d (before reset %d), want 1", inits, initsBefore)
	}

	// A second reset in the same connection clears the re-read values too.
	adapter.set(2, false)
	resetInfoMux(t, adapter, sessions)
	for _, c := range sessions {
		c.request(t, unread)
		c.expectInfo(t, infoValue(unread, 2))
		c.request(t, read[0])
		c.expectInfo(t, infoValue(read[0], 2))
	}
}

func TestInfoRequestInFlightAtReset(t *testing.T) {
	version := transport.AdapterInfoVersion
	old := infoFrames(infoValue(version, 0))
	for _, tc := range []struct {
		name string
		// reply is what the adapter sends while the request is open.
		reply [][]byte
		// late arrives after the callers have their outcome.
		late []byte
	}{
		{name: "no reply", reply: [][]byte{resettedFrame()}},
		{name: "late reply", reply: [][]byte{resettedFrame()}, late: infoFrames(infoValue(version, 1))},
		{name: "partial reply", reply: [][]byte{old[:6], resettedFrame()}},
		{name: "complete reply in the same chunk", reply: [][]byte{old, resettedFrame()}},
	} {
		for _, gateway := range []bool{false, true} {
			name := tc.name + "/session"
			if gateway {
				name = tc.name + "/gateway"
			}
			t.Run(name, func(t *testing.T) {
				adapter := newInfoAdapter(t)
				m, sessions := startInfoMux(t, adapter, 1)
				client := sessions[0]
				resetInfoMux(t, adapter, sessions)

				// The adapter holding the request shows it is in flight.
				adapter.set(0, true)
				var result <-chan infoResult
				if gateway {
					result = requestActiveInfoAsync(m, version)
				} else {
					client.request(t, version)
				}
				adapter.waitHeld(t, version)

				adapter.set(1, false)
				adapter.send(t, tc.reply...)
				if gateway {
					if got := awaitInfo(t, result); !errors.Is(got.err, ebuserrors.ErrAdapterReset) {
						t.Fatalf("RequestInfo = %x, %v, want ErrAdapterReset", got.data, got.err)
					}
				}
				client.expect(t, transport.ENHResResetted)
				if tc.late != nil {
					adapter.send(t, tc.late)
				}

				// The next frames answer the next request: nothing of the
				// overtaken one reached the session, and a late reply is not
				// taken for another field.
				id := transport.AdapterInfoHardwareID
				client.request(t, id)
				client.expectInfo(t, infoValue(id, 1))
				client.request(t, version)
				client.expectInfo(t, infoValue(version, 1))
			})
		}
	}
}

// The exchange a reset overtook still holds the adapter while its reply drains.
// A request for the same field made after the boundary waits for it, but must
// not end with its outcome.
func TestInfoRequestSameFieldAfterReset(t *testing.T) {
	version := transport.AdapterInfoVersion
	for _, late := range []bool{false, true} {
		for _, gateway := range []bool{false, true} {
			name := "no reply"
			if late {
				name = "late reply"
			}
			if gateway {
				name += "/gateway"
			} else {
				name += "/session"
			}
			t.Run(name, func(t *testing.T) {
				adapter := newInfoAdapter(t)
				m, sessions := startInfoMux(t, adapter, 1)
				client := sessions[0]
				resetInfoMux(t, adapter, sessions)

				adapter.set(0, true)
				var result <-chan infoResult
				if gateway {
					result = requestActiveInfoAsync(m, version)
				} else {
					client.request(t, version)
				}
				adapter.waitHeld(t, version)
				_, before := adapter.counts()

				adapter.set(1, false)
				resetInfoMux(t, adapter, sessions)
				if gateway {
					if got := awaitInfo(t, result); !errors.Is(got.err, ebuserrors.ErrAdapterReset) {
						t.Fatalf("RequestInfo = %x, %v, want ErrAdapterReset", got.data, got.err)
					}
					result = requestActiveInfoAsync(m, version)
				} else {
					client.request(t, version)
				}
				if late {
					adapter.send(t, infoFrames(infoValue(version, 0)))
				}

				if gateway {
					got := awaitInfo(t, result)
					if got.err != nil || !bytes.Equal(got.data, infoValue(version, 1)) {
						t.Fatalf("RequestInfo after RESETTED = %x, %v", got.data, got.err)
					}
				} else {
					client.expectInfo(t, infoValue(version, 1))
				}
				if _, after := adapter.counts(); after[version]-before[version] != 1 {
					t.Fatalf("version requests after RESETTED = %d, want 1", after[version]-before[version])
				}
			})
		}
	}
}

func TestInfoRequestUnanswered(t *testing.T) {
	adapter := newInfoAdapter(t)
	m, sessions := startInfoMux(t, adapter, 1)
	client, id := sessions[0], transport.AdapterInfoSupplyVolt
	resetInfoMux(t, adapter, sessions)

	adapter.set(0, true)
	result := requestActiveInfoAsync(m, id)
	adapter.waitHeld(t, id)
	if got := awaitInfo(t, result); !errors.Is(got.err, ebuserrors.ErrTimeout) {
		t.Fatalf("RequestInfo = %x, %v, want ErrTimeout", got.data, got.err)
	}
	adapter.set(1, false)
	// The unanswered exchange is still open: another field must wait for the
	// late reply to pass, and must not receive it.
	other := transport.AdapterInfoBusVoltage
	client.request(t, other)
	adapter.send(t, infoFrames(infoValue(id, 1)))
	client.expectInfo(t, infoValue(other, 1))
	// No reset came between, so the late reply is the value of its own field.
	if data, err := m.CachedInfo(id); err != nil || !bytes.Equal(data, infoValue(id, 1)) {
		t.Fatalf("CachedInfo(0x%02X) after the late reply = %x, %v", byte(id), data, err)
	}
}

func TestInfoRequestErrorReplyIsRetried(t *testing.T) {
	adapter := newInfoAdapter(t)
	_, sessions := startInfoMux(t, adapter, 1)
	client, id := sessions[0], transport.AdapterInfoTemperature
	resetInfoMux(t, adapter, sessions)

	length := transport.EncodeENH(transport.ENHResInfo, 3)
	started := transport.EncodeENH(transport.ENHResStarted, 0x31)
	hostError := transport.EncodeENH(transport.ENHResErrorHost, 0)
	for _, reply := range [][]byte{hostError[:], append(length[:], started[:]...)} {
		adapter.set(0, true)
		client.request(t, id)
		adapter.waitHeld(t, id)
		adapter.send(t, reply)
		for client.next(t).Command != transport.ENHResErrorHost {
			// The STARTED of the second reply also reaches the session.
		}
		adapter.set(1, false)
		client.request(t, id)
		client.expectInfo(t, infoValue(id, 1))
		resetInfoMux(t, adapter, sessions)
	}
}

func TestInfoRequestInFlightAtConnectionLoss(t *testing.T) {
	adapter := newInfoAdapter(t)
	m, sessions := startInfoMux(t, adapter, 1)
	client, id := sessions[0], transport.AdapterInfoHardwareID
	resetInfoMux(t, adapter, sessions)

	adapter.set(0, true)
	client.request(t, id)
	adapter.waitHeld(t, id)
	adapter.set(1, false)
	adapter.mu.Lock()
	conn := adapter.conn
	adapter.mu.Unlock()
	_ = conn.Close()
	client.expect(t, transport.ENHResErrorHost)

	// Nothing is read on request while there is no connection.
	client.request(t, id)
	client.expect(t, transport.ENHResErrorHost)
	client.expect(t, transport.ENHResResetted)
	_, before := adapter.counts()
	for _, field := range infoFields {
		data, err := requestActiveInfo(m, field)
		if err != nil || !bytes.Equal(data, infoValue(field, 1)) {
			t.Fatalf("RequestInfo(0x%02X) on the new connection = %x, %v", byte(field), data, err)
		}
	}
	if _, after := adapter.counts(); !maps.Equal(after, before) {
		t.Fatalf("a new connection's fields were requested again: %v, want %v", after, before)
	}
}

// countedInfoTransport reports a RESETTED that followed a complete reply, as
// the ENH transport does through its counter.
type countedInfoTransport struct {
	mockInfoTransport
	resets uint64
}

func (m *countedInfoTransport) BaudObservabilitySnapshot() transport.BaudObservabilitySnapshot {
	return transport.BaudObservabilitySnapshot{AdapterResetResponsesTotal: m.resets}
}

func TestPopulateInfoCache_ResettedDropsEarlierValues(t *testing.T) {
	t.Setenv(infoDelayMSEnv, "0")
	responses := func() map[transport.AdapterInfoID][]byte {
		out := map[transport.AdapterInfoID][]byte{}
		for _, id := range infoFields {
			out[id] = infoValue(id, 0)
		}
		return out
	}
	// The order in which one connection start reads the fields.
	order := []transport.AdapterInfoID{
		transport.AdapterInfoVersion,
		transport.AdapterInfoHardwareConf,
		transport.AdapterInfoHardwareID,
		transport.AdapterInfoResetInfo,
		transport.AdapterInfoTemperature,
		transport.AdapterInfoSupplyVolt,
		transport.AdapterInfoBusVoltage,
	}
	for at, reset := range order {
		for _, afterReply := range []bool{false, true} {
			var tr transport.RawTransport
			if afterReply {
				counted := &countedInfoTransport{mockInfoTransport: mockInfoTransport{responses: responses()}}
				counted.onRequest = func(id transport.AdapterInfoID) {
					if id == reset {
						counted.resets++
					}
				}
				tr = counted
			} else {
				tr = &mockInfoTransport{
					responses: responses(),
					errors:    map[transport.AdapterInfoID]error{reset: ebuserrors.ErrAdapterReset},
				}
			}
			m := &Mux{logger: testLogger(t)}
			if err := m.populateInfoCache(tr); err != nil {
				t.Fatalf("populateInfoCache() error = %v", err)
			}
			for _, id := range order[:at+1] {
				if _, err := m.CachedInfo(id); err == nil || !m.infoCleared[id] {
					t.Fatalf("reset at 0x%02X: field 0x%02X read before it is still served or not readable again", byte(reset), byte(id))
				}
			}
			later := order[at+1:]
			// A reset on the version leaves the capabilities unknown.
			if reset == transport.AdapterInfoVersion {
				if slices.ContainsFunc(later, func(id transport.AdapterInfoID) bool { return !m.infoCleared[id] }) {
					t.Fatalf("reset at version: cleared = %v", m.infoCleared)
				}
				continue
			}
			for _, id := range later {
				if data, err := m.CachedInfo(id); err != nil || !bytes.Equal(data, infoValue(id, 0)) {
					t.Fatalf("reset at 0x%02X: later field 0x%02X = %x, %v", byte(reset), byte(id), data, err)
				}
			}
		}
	}
}
