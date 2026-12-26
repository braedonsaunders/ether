package transcode

// A container can declare more time than it holds: a subtitle track that runs
// on past the film is enough. The playlist then lists segments no run can
// fill, and a player that reaches them has to be carried to its end.

// lastMediaSegLocked is the segment holding the last keyframe of a source that
// ends well before its declared duration, or -1 for any other source. The
// keyframe index has to reach the end of the file: too few bytes follow its
// last entry for the time that is still declared. An index that stops early
// leaves the rest of the film behind that entry and does not qualify.
func (s *Session) lastMediaSegLocked() int {
	points := s.info.Keyframes
	if s.liveInput || s.archiveInput || s.measuredMKV || s.total <= 0 || !s.plan.Keyframed() || len(points) < 2 {
		return -1
	}
	size := max(s.info.Size, s.info.FileSize)
	first, last := points[0], points[len(points)-1]
	film, declared := last.Time-first.Time, s.info.Duration-last.Time
	if film <= 0 || declared <= 0 || last.Offset <= first.Offset || size <= last.Offset {
		return -1
	}
	expected := float64(last.Offset-first.Offset) * declared.Seconds() / film.Seconds()
	if float64(size-last.Offset) > expected/4 {
		return -1
	}
	return s.plan.IndexAt(last.Time - s.base)
}
