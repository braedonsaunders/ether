package transcode

import "time"

// The sound of a film can end minutes before its picture: a dubbed track without the
// credits is enough. A DASH player fetches the sound on its own and needs every segment
// the manifest lists, so silence follows where the source has no more sound.

// soundEndLead is how far the picture has to be ahead of a sound that brings nothing more.
// ffmpeg itself holds the picture back for ten seconds while it waits for the sound.
const soundEndLead = 20 * time.Second

// soundEndLate is how long before the end of a film a missing sound counts as over while
// the run still goes on, up to a tenth of the film. Earlier, it can be a gap, and only a
// run that got to the end of the film knows.
const soundEndLate = 10 * time.Minute

// soundEnd is where the sound of the source that plays now ends.
type soundEnd struct {
	known bool
	at    time.Duration // on the session's clock
	seg   int           // first segment the sound does not fill
}

// noteSoundEndLocked looks whether the sound of run r is over while its picture goes on.
// It then leaves the segments without a full piece of sound to another run, and returns
// true when r has none that it could finish.
func (s *Session) noteSoundEndLocked(r *run, eof bool) bool {
	if s.cur != r || r.stopped || s.liveInput || s.archiveInput || s.total <= 0 || s.info.Duration <= 0 ||
		r.spec.SilenceAudio || r.spec.PadAudio || len(r.dash.tracks) != 2 || s.info.Video() == nil {
		return false
	}
	picture, sound := r.dash.tracks[0], r.dash.tracks[1]
	if !picture.hasMedia || !sound.drained {
		return false
	}
	at := s.base + r.spec.Start
	seg := r.startSeg
	if sound.hasMedia {
		at = sound.mediaEnd
		seg = max(sound.sl.last+1, r.startSeg)
	}
	end := s.base + s.info.Duration
	late := picture.mediaEnd-at >= soundEndLead && end-at <= min(soundEndLate, s.info.Duration/10)
	// After a sound of its own, the end of the run fills the last segment.
	whole := eof && end-picture.mediaEnd <= 2*s.segDur && (s.total-seg > 1 || !sound.hasMedia)
	if !late && !whole || seg >= s.total || r.planEnd > 0 && seg >= r.planEnd {
		return false
	}
	s.soundEnd = soundEnd{known: true, at: at - s.base, seg: seg}
	s.log.Info("the sound ends before the picture; silence follows", "run", r.seq, "segment", seg, "at", at-s.base, "total", s.total)
	sound.sl.pending, sound.sl.slot = nil, -1
	if seg > r.startSeg {
		r.planEnd = seg
		return false
	}
	return true
}

// fillSoundLocked prepares a run that begins at seg for a sound that ends early. A run
// before that end stops there. The next one plays the rest of the sound and goes on with
// silence, and a run behind the end has nothing but silence.
func (s *Session) fillSoundLocked(spec *runSpec, rp *runPlan, seg int) {
	if !s.soundEnd.known || !s.isDASH() {
		return
	}
	switch {
	case seg < s.soundEnd.seg:
		if rp.planEnd < 0 || s.soundEnd.seg < rp.planEnd {
			rp.planEnd = s.soundEnd.seg
		}
	case s.soundEnd.at-spec.Start > 100*time.Millisecond:
		spec.PadAudio = true
	default:
		spec.SilenceAudio = true
	}
}

// pictureReady reports a DASH run that has finished a segment of picture. When it still
// waits for its sound, the graphics card did its part.
func (r *run) pictureReady() bool {
	return r.dash != nil && len(r.dash.tracks) > 1 && r.dash.tracks[0].info.Handler == "vide" && r.dash.tracks[0].sl.count > 0
}
