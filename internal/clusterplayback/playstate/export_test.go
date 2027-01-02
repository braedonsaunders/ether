package playstate

import "time"

// Hold puts a row the test wrote itself under this store's renewal.
func (s *PlayStore) Hold(p PlayRecord) { s.renew(p) }

// RenewalBeforeEveryWrite has a renewal write between a save and its own write.
func (s *PlayStore) RenewalBeforeEveryWrite() { s.beforeWrite = s.writeUnsaved }

// Behind stops the renewal and saves as during a slow database, so that rows
// stay behind what the owner saved.
func (s *PlayStore) Behind() {
	s.cancel()
	s.wg.Wait()
	s.slow.Store(true)
}

// Unanswered makes a play's last renewal as old as age.
func (s *PlayStore) Unanswered(kind, id string, age time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key{kind, id}
	t := s.held[k]
	t.checked = time.Now().Add(-age)
	s.held[k] = t
}
