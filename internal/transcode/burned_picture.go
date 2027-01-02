package transcode

import (
	"encoding/binary"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// burnedPictureLead is how long before Start a run reads the picture subtitle
// that it burns in. A line is seldom up for longer; one that is stays lost.
const burnedPictureLead = 8 * time.Second

// burnedPictureSeek is where the input seek of a run goes that burns a picture
// subtitle (PGS, VobSub, DVB) and starts inside the title. Such a track puts an
// event up with one packet and takes it down with a later one: a run that seeks
// past the first never draws the event. So the input is read from earlier, and
// the video packets before video are dropped before the decoder, which makes the
// earlier seek cost the reading alone. Both are title times. ok is false when the
// run needs none, or when nothing says where its picture can begin to be decoded.
func burnedPictureSeek(s runSpec) (seek, video time.Duration, ok bool) {
	if s.Start <= 0 || !s.Features.inputBSF || !s.Decision.BurnSubtitles || !s.Decision.EncodesVideo(s.Info) ||
		s.LiveInput || s.LoopInput || s.ArchiveInput || s.RTXTimeline || s.CopyOrigin || s.HasSeekFrom ||
		pceOutputSeeks(s) || selectedInputBitmapSubtitle(s) == nil {
		return 0, 0, false
	}
	switch s.Info.Container {
	case "mpegts", "mpeg":
		// No index. The decoder begins at the first keyframe after this, as it
		// does after mpegtsSeekLead.
		video = s.Start - mpegtsSeekLeadDuration
	default:
		if video, ok = indexedKeyframeBefore(s.Info, s.Start); !ok {
			return 0, 0, false
		}
	}
	seek = max(0, s.Start-burnedPictureLead)
	// A keyframe this far back is read from anyway.
	if video <= seek {
		return 0, 0, false
	}
	return seek, video, true
}

// onInputClock places a title time on the clock of an input that was sought to
// seek: the title's own, or one that begins there.
func (s runSpec) onInputClock(at, seek time.Duration) time.Duration {
	if s.titleClock() {
		return at
	}
	return at - seek
}

// indexedKeyframeBefore is a time that drops no packet from the last indexed
// keyframe at or before at, on. Dropping that keyframe would hold the picture
// back to the next one, so the time is a little early.
func indexedKeyframeBefore(info core.MediaInfo, at time.Duration) (time.Duration, bool) {
	// The index counts in the file's own timestamps. Where they start isn't
	// always known; they seldom start past a second.
	origin, margin := time.Duration(0), time.Second
	if info.FormatStartTime != nil {
		origin, margin = *info.FormatStartTime, 100*time.Millisecond
	}
	var found time.Duration
	ok := false
	if isVerifiedContainerKeyframeSource(info.KeyframesSource) {
		n := sort.Search(len(info.Keyframes), func(i int) bool { return info.Keyframes[i].Time-origin > at })
		if ok = n > 0; ok {
			found = info.Keyframes[n-1].Time
		}
	} else {
		// The server that sent these had checked them.
		var next time.Duration
		for sent := info.KeyframeTimes; ; {
			step, n := binary.Uvarint(sent)
			if n <= 0 {
				break
			}
			sent = sent[n:]
			next += time.Duration(step) * keyframeTimeStep
			// The keyframe is anywhere in the step that next begins.
			if next+keyframeTimeStep-origin > at {
				break
			}
			found, ok = next, true
		}
	}
	if !ok {
		return 0, false
	}
	return found - origin - margin, true
}

// A time sent to another server is cut to keyframeTimeStep, which only moves it
// earlier, and written as its distance from the one before: a byte for a
// keyframe up to 1.27 s after the last, two up to 163 s. maxKeyframeTimes keeps
// the list, a third longer as base64, well inside one message.
const (
	keyframeTimeStep = 10 * time.Millisecond
	maxKeyframeTimes = 18 << 10
)

// packKeyframeTimes is a verified index as another server needs it to burn in a
// picture subtitle. nil when there is none, or it is too long to send.
func packKeyframeTimes(info core.MediaInfo) []byte {
	if !isVerifiedContainerKeyframeSource(info.KeyframesSource) {
		return nil
	}
	var out []byte
	var last int64
	for _, point := range info.Keyframes {
		at := int64(point.Time / keyframeTimeStep)
		if point.Time < 0 || at < last {
			return nil
		}
		out = binary.AppendUvarint(out, uint64(at-last))
		if last = at; len(out) > maxKeyframeTimes {
			return nil
		}
	}
	return out
}
