// Package failover tracks the preferred connection endpoint of a channel.
package failover

import (
	"net/http"
	"sync"
	"time"
)

const (
	ConnectTimeout = 60 * time.Second
	probeInterval  = 60 * time.Second
	recoveryTarget = 3
)

// State belongs to one immutable list of endpoints. Replacing the configuration
// detaches old requests and outstanding probes from the new state.
type State struct {
	mu      sync.Mutex
	current Line
	probes  []recovery
	base    *http.Client
	client  *http.Client
}

type Line struct {
	Index int
	epoch uint64
}

type recovery struct {
	next time.Time
	ok   int
	busy bool
}

func New(count int) *State {
	return &State{probes: make([]recovery, count)}
}

func (s *State) Current() Line {
	if s == nil {
		return Line{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// Failed advances only once for concurrent failures on the same line. Never
// wrap to a cooling primary when the last standby is also unreachable.
func (s *State) Failed(line Line, now time.Time) (Line, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == line && line.Index+1 < len(s.probes) {
		s.probes[line.Index] = recovery{next: now.Add(probeInterval)}
		s.current.Index++
		s.current.epoch++
	}
	return s.current, s.current.Index > line.Index
}

// Due lets the scheduler reserve worker slots only for eligible lines.
func (s *State) Due(index int, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.due(index, now)
}

func (s *State) due(index int, now time.Time) bool {
	return index >= 0 && index < s.current.Index && !s.probes[index].busy && !now.Before(s.probes[index].next)
}

// Probe only previously failed lines above the current one. A stale result
// cannot promote a line that failed again while this check was in flight.
func (s *State) Probe(index int, now time.Time, check func() bool) {
	s.mu.Lock()
	if !s.due(index, now) {
		s.mu.Unlock()
		return
	}
	p := &s.probes[index]
	p.busy = true
	p.next = now.Add(probeInterval)
	stamp := p.next
	s.mu.Unlock()
	ok := check()
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.next != stamp {
		return
	}
	p.busy = false
	if !ok {
		p.ok = 0
		return
	}
	p.ok++
	if p.ok >= recoveryTarget && index < s.current.Index {
		s.current.Index = index
		s.current.epoch++
	}
}
