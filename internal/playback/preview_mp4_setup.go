package playback

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// A picture from an MP4's index needs the decoder's setup, which stands near
// the start of the movie header (moov). Facts that come from the store don't
// have it, so it's looked for here once for a play.

const (
	mp4SetupRead  = 64 << 10
	mp4SetupReads = 8 // more boxes than any real file has in front of its moov
)

// mp4Setup is where the search for a play's setup has got to.
type mp4Setup struct {
	busy, over atomic.Bool
	// Only who has set busy uses these.
	at    int64
	reads int
	asked bool // the source, for the one piece it may be asked for
}

// searchMP4Setup goes on with the search. An error from read ends it for now.
// The file is a stranger's: each step moves on by a box, the steps are counted,
// and nothing is as large as a box claims to be.
func (g *generation) searchMP4Setup(size int64, read func(off, length int64) ([]byte, error)) error {
	for s := &g.preview.setup; !s.over.Load(); {
		if s.at >= size || s.reads >= mp4SetupReads {
			s.over.Store(true)
			break
		}
		data, err := read(s.at, min(mp4SetupRead, size-s.at))
		if err != nil {
			return err
		}
		s.reads++
		moov, next, ok := mp4MoovStart(data, s.at, size)
		if moov != nil {
			g.addMP4Setup(moov)
		}
		if moov != nil || !ok {
			s.over.Store(true)
			break
		}
		s.at = next
	}
	return nil
}

// FindPreviewSetup looks for the decoder's setup of an MP4 in what is here.
// With fetch it may ask the source for one missing piece, once in a play and
// within all limits of FetchPreview. sent is the number of requests.
// errors.ErrUnsupported: nothing will be found.
func (m *Manager) FindPreviewSetup(ctx context.Context, input string, fetch bool) (sent int, err error) {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return 0, core.ErrNotAvailable
	}
	defer g.release()
	src, ok := g.from().(core.HeldReaderAt)
	if !ok {
		return 0, errors.ErrUnsupported
	}
	if !g.lacksMP4Setup() {
		return 0, errors.ErrUnsupported
	}
	s := &g.preview.setup
	if !s.busy.CompareAndSwap(false, true) {
		return 0, core.ErrNotAvailable
	}
	defer s.busy.Store(false)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if g.ctx != nil {
		defer context.AfterFunc(g.ctx, cancel)()
	}
	err = g.searchMP4Setup(g.src.Size(), func(off, length int64) ([]byte, error) {
		if src.HeldFrom(off, length) < length {
			if !fetch {
				return nil, core.ErrNotAvailable
			}
			if s.asked {
				return nil, errors.ErrUnsupported
			}
			filler, ok := src.(previewFiller)
			if !ok {
				return nil, errors.ErrUnsupported
			}
			n, err := m.fillPreview(ctx, input, g, filler, 0, off, length) // it counts like the first picture
			sent += n
			s.asked = n > 0
			if err != nil {
				return nil, err
			}
			if src.HeldFrom(off, length) < length {
				return nil, errors.ErrUnsupported
			}
		}
		return m.readHeldSpan(ctx, g, off, length)
	})
	if err == nil && g.lacksMP4Setup() {
		err = errors.ErrUnsupported
	}
	return sent, err
}

// mp4MoovStart looks for the moov among the boxes at the start of data, which
// stands at off in the file. It returns the beginning of its content, or where
// to read next.
func mp4MoovStart(data []byte, off, size int64) (moov []byte, next int64, ok bool) {
	for pos := int64(0); ; {
		kind, start, end, there, err := previewBoxAt(data, pos)
		if err != nil || there && end > size-off {
			return nil, 0, false
		}
		// The rest of data can be too little of it. Then read from there.
		if !there || kind == "moov" && pos > 0 && end > int64(len(data)) {
			return nil, off + pos, pos > 0
		}
		if kind == "moov" {
			return data[start:min(end, int64(len(data)))], 0, true
		}
		if pos = end; pos >= int64(len(data)) {
			return nil, off + pos, true
		}
	}
}

// mp4VideoSetup returns the setup of the only video track, from the beginning
// of a moov. The index is of any one that has the tables for it, and a saved
// index doesn't say whose it is. So with a second track of pictures, such as a
// cover, there is no setup. One that stands beyond moov isn't seen.
func mp4VideoSetup(moov []byte, facts *core.StreamInfo) (config string) {
	videos := 0
	eachMP4Box(moov, func(kind string, trak []byte, _ bool) bool {
		if kind != "trak" {
			return true
		}
		mdia, _ := mp4BoxIn(trak, "mdia")
		handler, whole := mp4BoxIn(mdia, "hdlr")
		if !whole || len(handler) < 12 {
			config = "" // nobody knows what it is
			return false
		}
		if string(handler[8:12]) != "vide" {
			return true
		}
		if videos++; videos > 1 {
			config = ""
			return false
		}
		if facts.StreamIdentifier != "" && mp4TrackID(trak) != facts.StreamIdentifier {
			return false
		}
		minf, _ := mp4BoxIn(mdia, "minf")
		stbl, _ := mp4BoxIn(minf, "stbl")
		if stsd, whole := mp4BoxIn(stbl, "stsd"); whole {
			if codec, found := transcode.PreviewDecoderConfig(stsd); codec == facts.Codec {
				config = found
			}
		}
		return true
	})
	return config
}

// mp4TrackID is the ID as StreamInfo.StreamIdentifier has it.
func mp4TrackID(trak []byte) string {
	tkhd, _ := mp4BoxIn(trak, "tkhd")
	at := 12
	if len(tkhd) != 0 && tkhd[0] == 1 {
		at = 20
	}
	if len(tkhd) < at+4 {
		return ""
	}
	return strconv.FormatUint(uint64(binary.BigEndian.Uint32(tkhd[at:])), 10)
}

func mp4BoxIn(data []byte, want string) (content []byte, whole bool) {
	eachMP4Box(data, func(kind string, body []byte, all bool) bool {
		if kind == want {
			content, whole = body, all
		}
		return kind != want
	})
	return content, whole
}

// eachMP4Box visits the boxes that begin in data. The content of the last one
// can be cut off.
func eachMP4Box(data []byte, visit func(kind string, body []byte, whole bool) (more bool)) {
	for pos := int64(0); ; {
		kind, start, end, ok, err := previewBoxAt(data, pos)
		if !ok || err != nil || !visit(kind, data[start:min(end, int64(len(data)))], end <= int64(len(data))) {
			return
		}
		pos = end
	}
}

// lacksMP4Setup reports whether only the setup is missing for the play's
// pictures. It's asked often, so it copies nothing.
func (g *generation) lacksMP4Setup() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return transcode.LacksPreviewSetup(g.info)
}

// addMP4Setup takes the setup from the beginning of a moov into the play's
// facts. Others can be reading a snapshot of them, so the streams are replaced
// and not changed. It reports whether there was one.
func (g *generation) addMP4Setup(moov []byte) (found bool) {
	var facts core.StreamInfo
	g.mu.Lock()
	if video := g.info.Video(); video != nil {
		facts = *video
	}
	g.mu.Unlock()
	config := mp4VideoSetup(moov, &facts)
	if config == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	info := g.info
	info.Streams = slices.Clone(info.Streams)
	video := info.Video()
	if video == nil || video.Codec != facts.Codec || video.StreamIdentifier != facts.StreamIdentifier || video.PreviewDecoderConfig != "" {
		return false
	}
	video.PreviewDecoderConfig = config
	g.info = info
	g.previewMediaVersion.Add(1) // the next report brings the new facts
	return true
}
