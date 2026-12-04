package logstore

// DetachJournalForTest makes the journal unwritable, as a full or failed disk would:
// Record keeps records in the in-memory overflow until the returned function puts the
// journal back. For tests of callers that must not treat such a record as durable.
func (s *Store) DetachJournalForTest() (restore func()) {
	s.mu.Lock()
	f := s.f
	s.f = nil
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.f = f
		s.mu.Unlock()
		s.wake()
	}
}
