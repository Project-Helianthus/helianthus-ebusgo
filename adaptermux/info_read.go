package adaptermux

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// Every RESETTED invalidates the INFO cache. A field it removed is read from
// the adapter again when somebody asks for it. The read loop owns the adapter
// stream and the upstream transport ignores INFO frames there, so infoLink
// observes the same bytes and collects the reply without stopping the loop.

const (
	// infoReadTimeout bounds how long one caller waits for a cleared field.
	// An unanswered request keeps the adapter's INFO exchange for twice that,
	// so that a late reply is not taken for the next field: a reply carries no
	// INFO ID.
	infoReadTimeout = 2 * time.Second
	// infoResetDrain is how long after a RESETTED the reply to the request it
	// overtook is still awaited, and discarded, before the next request.
	infoResetDrain = 500 * time.Millisecond
)

var (
	errInfoUnavailable = errors.New("adaptermux: INFO not available")
	errInfoReset       = fmt.Errorf("adaptermux: adapter reset during INFO request: %w", ebuserrors.ErrAdapterReset)
)

// infoLink is one adapter connection as the steady-state transport sees it.
type infoLink struct {
	net.Conn
	mux    *Mux
	parser transport.ENHParser // used by Read only
	// writeMu keeps the frames of the transport and INFO requests whole.
	writeMu sync.Mutex
}

// Read observes every chunk before the transport gets it, so the cache is
// cleared before the read loop can deliver the reset boundary.
func (l *infoLink) Read(p []byte) (int, error) {
	n, err := l.Conn.Read(p)
	if n > 0 {
		msgs, parseErr := l.parser.Parse(p[:n])
		l.mux.observeInfoStream(l, msgs)
		if parseErr != nil {
			l.parser.Reset()
		}
	}
	// The transport drops a partial frame on a read timeout; so does this.
	if err != nil && isNetTimeout(err) {
		l.parser.Reset()
	}
	return n, err
}

func (l *infoLink) Write(p []byte) (int, error) {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return l.Conn.Write(p)
}

// infoRead is the one INFO exchange the adapter has open. Mux.infoCacheMu
// guards it; err is stable once done is closed.
type infoRead struct {
	id       transport.AdapterInfoID
	expires  time.Time // after this another request may replace it
	want     int       // announced payload length, -1 until it arrives
	payload  []byte
	finished bool
	err      error
	done     chan struct{} // closed when the callers have their outcome
	free     chan struct{} // closed when the next request may be sent
}

func (m *Mux) finishInfoReadLocked(r *infoRead, err error) {
	if !r.finished {
		r.finished = true
		r.err = err
		close(r.done)
	}
}

func (m *Mux) releaseInfoReadLocked(err error) {
	if r := m.infoInFlight; r != nil {
		m.finishInfoReadLocked(r, err)
		m.infoInFlight = nil
		close(r.free)
	}
}

// observeInfoStream applies the frames of one chunk in wire order, under one
// lock: a caller never sees a reply that a RESETTED in the same chunk voids.
func (m *Mux) observeInfoStream(link *infoLink, msgs []transport.ENHMessage) {
	control := func(msg transport.ENHMessage) bool { return msg.Command != transport.ENHResReceived }
	if !slices.ContainsFunc(msgs, control) {
		return
	}
	m.infoCacheMu.Lock()
	defer m.infoCacheMu.Unlock()
	if m.infoLink != link {
		return
	}
	for _, msg := range msgs {
		m.observeInfoFrameLocked(msg)
	}
}

func (m *Mux) observeInfoFrameLocked(msg transport.ENHMessage) {
	if msg.Command == transport.ENHResResetted {
		m.infoResets++
		m.clearInfoAfterResetLocked()
	}
	r := m.infoInFlight
	if r == nil {
		return
	}
	switch msg.Command {
	case transport.ENHResResetted:
		m.finishInfoReadLocked(r, errInfoReset)
		if r.want >= 0 {
			// The RESETTED ended a reply that had begun.
			m.releaseInfoReadLocked(errInfoReset)
		} else if drain := time.Now().Add(infoResetDrain); drain.Before(r.expires) {
			r.expires = drain
		}
	case transport.ENHResInfo:
		if r.want < 0 {
			r.want = int(msg.Data)
		} else {
			r.payload = append(r.payload, msg.Data)
		}
		if len(r.payload) < r.want {
			return
		}
		if !r.finished {
			if m.infoCache == nil {
				m.infoCache = make(map[transport.AdapterInfoID][]byte)
			}
			m.infoCache[r.id] = append([]byte{}, r.payload...)
			delete(m.infoCleared, r.id)
		}
		m.releaseInfoReadLocked(nil)
	case transport.ENHResErrorHost:
		m.releaseInfoReadLocked(fmt.Errorf("adaptermux: INFO id 0x%02X: %w", byte(r.id), ebuserrors.ErrAdapterHostError))
	case transport.ENHResStarted, transport.ENHResFailed, transport.ENHResErrorEBUS:
		// These end an INFO reply only once it has begun.
		if r.want >= 0 {
			m.releaseInfoReadLocked(fmt.Errorf("adaptermux: INFO id 0x%02X reply interrupted: %w", byte(r.id), ebuserrors.ErrInvalidPayload))
		}
	}
}

// clearInfoAfterReset empties the cache on an adapter reset and remembers the
// fields it held, which are the ones to read again on request.
func (m *Mux) clearInfoAfterReset() {
	m.infoCacheMu.Lock()
	m.clearInfoAfterResetLocked()
	m.infoCacheMu.Unlock()
}

func (m *Mux) clearInfoAfterResetLocked() {
	if len(m.infoCache) > 0 && m.infoCleared == nil {
		m.infoCleared = make(map[transport.AdapterInfoID]bool)
	}
	for id := range m.infoCache {
		m.infoCleared[id] = true
	}
	m.infoCache = nil
}

// readInfo calls use with the value of one INFO field, reading a field that an
// adapter reset removed from the adapter first. use runs under infoCacheMu, so
// whatever it queues precedes the boundary of any later reset; it must not
// block. An adapter reset while waiting returns an error that wraps
// ErrAdapterReset. It must not be called from the read loop.
func (m *Mux) readInfo(id transport.AdapterInfoID, cancel <-chan struct{}, use func([]byte)) error {
	var ctxDone <-chan struct{}
	if m.ctx != nil {
		ctxDone = m.ctx.Done()
	}
	deadline := time.NewTimer(infoReadTimeout)
	defer deadline.Stop()
	timedOut := fmt.Errorf("adaptermux: INFO id 0x%02X: %w", byte(id), ebuserrors.ErrTimeout)

	m.infoCacheMu.Lock()
	resets := m.infoResets
	for {
		if m.infoResets != resets {
			m.infoCacheMu.Unlock()
			return errInfoReset
		}
		if data, ok := m.infoCache[id]; ok {
			use(data)
			m.infoCacheMu.Unlock()
			return nil
		}
		link := m.infoLink
		if link == nil || !m.infoCleared[id] || m.connectionLossDelegated.Load() {
			err := errInfoUnavailable
			if len(m.infoCache) > 0 {
				err = fmt.Errorf("adaptermux: INFO id 0x%02X not cached", byte(id))
			}
			m.infoCacheMu.Unlock()
			return err
		}

		r := m.infoInFlight
		if r != nil && !time.Now().Before(r.expires) {
			m.releaseInfoReadLocked(timedOut)
			r = nil
		}
		send := r == nil
		if send {
			r = &infoRead{
				id:      id,
				expires: time.Now().Add(2 * infoReadTimeout),
				want:    -1,
				done:    make(chan struct{}),
				free:    make(chan struct{}),
			}
			m.infoInFlight = r
		}
		// An exchange that already has its outcome was overtaken by a reset
		// before this caller could join it: only wait for the adapter, the
		// outcome belongs to the earlier callers.
		overtaken := r.finished
		wake := r.done
		if overtaken {
			wake = r.free
		}
		expired := time.NewTimer(time.Until(r.expires))
		m.infoCacheMu.Unlock()

		if send {
			m.sendInfoRequest(link, r)
		}
		var err error
		select {
		case <-wake:
		case <-expired.C:
		case <-deadline.C:
			err = timedOut
		case <-cancel:
			err = errInfoUnavailable
		case <-ctxDone:
			err = fmt.Errorf("adaptermux: %w", m.ctx.Err())
		}
		expired.Stop()
		if err != nil {
			return err
		}

		m.infoCacheMu.Lock()
		if !overtaken && m.infoResets == resets && r.id == id && r.finished && r.err != nil {
			m.infoCacheMu.Unlock()
			return r.err
		}
	}
}

func (m *Mux) sendInfoRequest(link *infoLink, r *infoRead) {
	var err error
	if m.cfg.WriteTimeout > 0 {
		err = link.SetWriteDeadline(time.Now().Add(m.cfg.WriteTimeout))
	}
	if err == nil {
		frame := transport.EncodeENH(transport.ENHReqInfo, byte(r.id))
		_, err = link.Write(frame[:])
	}
	if err == nil {
		return
	}
	m.infoCacheMu.Lock()
	if m.infoInFlight == r {
		m.releaseInfoReadLocked(fmt.Errorf("adaptermux: INFO id 0x%02X request: %w", byte(r.id), err))
	}
	m.infoCacheMu.Unlock()
}
