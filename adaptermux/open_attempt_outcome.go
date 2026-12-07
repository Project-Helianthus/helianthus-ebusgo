package adaptermux

import (
	"log"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
)

func rejectAdapterDirectConfig(err error) error {
	return &AdapterDirectConfigError{err: engine.RejectConfig(err)}
}

var handshakeLine = regexp.MustCompile(`adaptermux: INIT attempt ([0-9]+)(?:: features=0x([0-9A-Fa-f]{2}) \(want 0x[0-9A-Fa-f]{2}\)| failed: (.*) \(retrying\))`)

// handshakeTrace records failed or unconfirmed mux INIT attempts during open.
// The mux keeps the logger, so it continues forwarding after recording ends.
type handshakeTrace struct {
	mu       sync.Mutex
	finished atomic.Bool
	outcome  engine.HandshakeOutcome
}

func (trace *handshakeTrace) logger(target *log.Logger) *log.Logger {
	if target == nil {
		target = log.Default()
	}
	return log.New(handshakeTraceWriter{trace: trace, target: target}, "", 0)
}

type handshakeTraceWriter struct {
	trace  *handshakeTrace
	target *log.Logger
}

func (writer handshakeTraceWriter) Write(p []byte) (int, error) {
	line := string(p)
	writer.trace.observe(line)
	// Pass the original message through the target logger, using the mux's
	// call site for any file and line prefix.
	if err := writer.target.Output(4, line); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (trace *handshakeTrace) observe(line string) {
	if trace.finished.Load() {
		return
	}
	match := handshakeLine.FindStringSubmatch(line)
	if match == nil {
		return
	}
	attempt, err := strconv.Atoi(match[1])
	if err != nil {
		return
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if trace.finished.Load() {
		return
	}
	if attempt > trace.outcome.Attempts {
		trace.outcome.Attempts = attempt
	}
	if match[2] != "" {
		value, _ := strconv.ParseUint(match[2], 16, 8)
		trace.outcome.Features = append(trace.outcome.Features, byte(value))
		return
	}
	trace.outcome.Payloads = append(trace.outcome.Payloads, engine.HandshakePayloadClassText(match[3]))
}

func (trace *handshakeTrace) finish(err error) error {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	trace.finished.Store(true)
	if err == nil || trace.outcome.Attempts == 0 {
		return err
	}
	outcome := engine.HandshakeOutcome{
		Attempts: trace.outcome.Attempts,
		Features: append([]byte(nil), trace.outcome.Features...),
		Payloads: append([]string(nil), trace.outcome.Payloads...),
	}
	return &engine.HandshakeFailure{Cause: err, Outcome: outcome}
}
