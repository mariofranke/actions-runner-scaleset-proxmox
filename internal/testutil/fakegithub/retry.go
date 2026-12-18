package fakegithub

import "fmt"

// ActiveSessionID returns an opaque test identifier for observing
// supervisor retries independently of the service's readiness signal.
func (s *Server) ActiveSessionID(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entryFor(name, "ActiveSessionID")
	if entry.session == nil || entry.session.closed.Load() {
		return ""
	}
	return entry.session.id.String()
}

// InterruptAndUnregister simulates a malformed queue response and the
// disappearance of an ephemeral registration, without JobCompleted.
func (s *Server) InterruptAndUnregister(name string, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entryFor(name, "InterruptAndUnregister")
	if entry.session == nil || entry.session.closed.Load() {
		return fmt.Errorf("no session on %s", name)
	}
	if _, ok := s.runners[id]; !ok {
		return fmt.Errorf("runner %d missing", id)
	}
	select {
	case entry.session.pending <- []byte("{"):
		delete(s.runners, id)
		return nil
	default:
		return fmt.Errorf("queue full on %s", name)
	}
}
