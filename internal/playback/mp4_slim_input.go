package playback

import (
	"context"
	"encoding/binary"
	"strconv"
	"strings"
	"time"
)

// Below this size FFmpeg's wait is too short to be worth a changed view.
const slimMovieMin = 4 << 20

const slimBuildLimit = 10 * time.Second

// The tables FFmpeg builds a track's index from. Renaming one to "free" hides
// it without moving a byte.
var slimTables = map[string]bool{"stts": true, "ctts": true, "stsc": true, "stsz": true, "stz2": true, "stco": true,
	"co64": true, "stss": true, "stps": true, "sbgp": true, "sgpd": true}

// mp4KeepTracksInput builds the view named by keep, a list of track numbers in
// file order. A nil view with a nil error means the file is served unchanged.
func (m *Manager) mp4KeepTracksInput(ctx context.Context, g *generation, keep string) (*hevcCopyView, error) {
	g.hevcCopyMu.Lock()
	defer g.hevcCopyMu.Unlock()
	if view, ok := g.keepTracks[keep]; ok {
		return view, nil
	}
	wanted := map[int]bool{}
	for _, field := range strings.Split(keep, ",") {
		n, err := strconv.Atoi(field)
		if err != nil || n < 0 || len(wanted) == 64 {
			return nil, errIndex
		}
		wanted[n] = true
	}
	// FFmpeg gets no byte until the view is known. Give up long before its
	// read timeout: a slow source is better served as it is.
	build, cancel := context.WithTimeout(ctx, slimBuildLimit)
	defer cancel()
	r := &indexReader{ctx: build, src: hevcCopyReader{m, g, build}, size: g.src.Size(), left: copyMovieLimit + (32 << 10)}
	view, err := buildKeepTracksView(r, wanted, slimMovieMin)
	if ctx.Err() == nil {
		// Remember a file that cannot be narrowed, so that every range
		// request of the run gets the same bytes.
		if g.keepTracks == nil {
			g.keepTracks = map[string]*hevcCopyView{}
		}
		g.keepTracks[keep] = view
	}
	return view, err
}

func buildKeepTracksView(r *indexReader, wanted map[int]bool, minimum int64) (*hevcCopyView, error) {
	var movieStart, movieSize, movieHeader int64
	for off, boxes := int64(0), 0; off < r.size; boxes++ {
		if boxes == 1024 {
			return nil, errIndex
		}
		kind, size, header, err := r.mp4BoxHeader(off, r.size)
		if err != nil {
			return nil, err
		}
		switch kind {
		case "moof":
			return nil, nil // fragmented
		case "moov":
			if movieSize != 0 || size > copyMovieLimit {
				return nil, errIndex
			}
			movieStart, movieSize, movieHeader = off, size, header
		}
		off += size
	}
	if movieSize == 0 || movieSize < minimum {
		return nil, nil
	}
	movie, err := r.read(movieStart, int(movieSize))
	if err != nil {
		return nil, err
	}
	view := &hevcCopyView{size: r.size}
	track := 0
	// walk follows one branch of the box tree and fails on any length that
	// does not fit its parent.
	var walk func(from, to int, path []string) error
	walk = func(from, to int, path []string) error {
		for off := from; off < to; {
			if to-off < 8 {
				return errIndex
			}
			size, header := int64(binary.BigEndian.Uint32(movie[off:])), 8
			kind := string(movie[off+4 : off+8])
			if size == 1 {
				if to-off < 16 {
					return errIndex
				}
				size, header = int64(binary.BigEndian.Uint64(movie[off+8:])), 16
			}
			if size < int64(header) || size > int64(to-off) {
				return errIndex
			}
			end := off + int(size)
			switch {
			case len(path) == 0 && kind == "mvex":
				return errIndex
			case len(path) == 0 && kind == "trak":
				// Kept tracks are walked too, for their lengths.
				if err := walk(off+header, end, []string{"trak"}); err != nil {
					return err
				}
				track++
			case len(path) == 1 && kind == "mdia", len(path) == 2 && kind == "minf", len(path) == 3 && kind == "stbl":
				if err := walk(off+header, end, append(path, kind)); err != nil {
					return err
				}
			case len(path) == 4 && slimTables[kind] && !wanted[track]:
				view.patches = append(view.patches, hevcCopyPatch{movieStart + int64(off) + 4, []byte("free")})
			}
			off = end
		}
		return nil
	}
	if err := walk(int(movieHeader), len(movie), nil); err != nil {
		return nil, err
	}
	for n := range wanted {
		if n >= track {
			return nil, errIndex // the track list and the file disagree
		}
	}
	if len(view.patches) == 0 {
		return nil, nil
	}
	return view, nil
}
