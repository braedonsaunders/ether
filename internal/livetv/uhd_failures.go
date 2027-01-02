package livetv

// noteUHDPicture is called when a 4K channel has made its first piece. The first
// one after a start withdraws the notice of an earlier version, which held new
// channels at 1080p after two failures.
func (s *Service) noteUHDPicture() {
	s.uhdPlayed.Do(func() {
		if s.o.UHDWorks != nil {
			go s.o.UHDWorks()
		}
	})
}
