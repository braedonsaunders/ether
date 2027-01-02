package transcode

import (
	"bytes"
	"errors"
	"hash/maphash"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// runLines passes the text of successive encoder runs on by whole lines. A later
// run reads the source from before where the one it replaces had got to, so a
// line an earlier run sent is not sent again. Lines alike within one run are the
// track's own.
type runLines struct {
	part      []byte
	seed      maphash.Seed
	had, this map[uint64]int // by line: the most an earlier run had, and this one has
}

// next forgets the unfinished line of a run that another replaces.
func (l *runLines) next() {
	for line, n := range l.this {
		l.had[line] = max(l.had[line], n)
	}
	clear(l.this)
	l.part = nil
}

// take returns the whole lines data completes that the app doesn't have.
func (l *runLines) take(data []byte) (out []byte) {
	l.part = append(l.part, data...)
	for {
		end := bytes.IndexByte(l.part, '\n') + 1
		if end == 0 {
			return out
		}
		line := l.part[:end]
		l.part = l.part[end:]
		if bytes.HasPrefix(line, []byte("Dialogue:")) {
			id := maphash.Bytes(l.seed, line)
			l.this[id]++
			if l.this[id] <= l.had[id] {
				continue
			}
		}
		out = append(out, line...)
	}
}

// ServeSoftSubtitle attaches to the ASS output of the active encoder. The
// output belongs to the run, not the HTTP request, so retries do not open a
// second source reader. Encoder replacements are followed on the same stream.
func (s *Session) ServeSoftSubtitle(w http.ResponseWriter, req *http.Request, index int) bool {
	s.mu.Lock()
	if s.closed || s.softSubtitleStream == nil || *s.softSubtitleStream != index {
		s.mu.Unlock()
		return false
	}
	track := findStream(s.info, s.softSubtitleInputIndex, "subtitle")
	plain := track != nil && (strings.EqualFold(track.Codec, "subrip") || strings.EqualFold(track.Codec, "srt"))
	s.mu.Unlock()
	// The text stops short of the film's end. A server that relays it must
	// not take that for the end: it goes on from another conversion.
	cut := func() bool {
		if core.RelayedText(req.Context()) {
			panic(http.ErrAbortHandler)
		}
		return true
	}
	w.Header().Set("Content-Type", "text/x-ssa")
	flusher, _ := w.(http.Flusher)
	if plain {
		// SRT has no embedded ASS styles. Start the parser immediately even
		// while the encoder is probing a slow source.
		if _, err := io.WriteString(w, subtitles.ASSHeader); err != nil {
			return true
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	keepalive := time.NewTicker(4 * time.Second)
	defer keepalive.Stop()
	var file *os.File
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	var seq int
	var header []byte
	stripHeader := plain
	lines := runLines{seed: maphash.MakeSeed(), had: map[uint64]int{}, this: map[uint64]int{}}
	buf := make([]byte, 32<<10)
	for {
		s.mu.Lock()
		closed, r := s.closed, s.cur
		s.mu.Unlock()
		if closed {
			return cut()
		}
		if r != nil && r.spec.SoftSubtitlePath == "" {
			return true // the selected track is absent after source failover
		}
		if r != nil && r.seq != seq {
			if file != nil {
				_ = file.Close()
				file = nil
			}
			seq = r.seq
			lines.next()
			header = nil
			stripHeader = plain
		}
		if r != nil && file == nil && r.spec.SoftSubtitlePath != "" {
			f, err := os.Open(r.spec.SoftSubtitlePath)
			if err == nil {
				file = f
			} else if !errors.Is(err, os.ErrNotExist) {
				return cut()
			}
		}
		if file != nil {
			n, err := file.Read(buf)
			if n > 0 {
				data := buf[:n]
				if stripHeader {
					header = append(header, data...)
					if len(header) > 1<<20 {
						return cut()
					}
					events := bytes.Index(header, []byte("[Events]"))
					if events < 0 {
						continue
					}
					line := bytes.IndexByte(header[events:], '\n')
					if line < 0 {
						continue
					}
					format := events + line + 1
					end := bytes.IndexByte(header[format:], '\n')
					if end < 0 {
						continue
					}
					data = header[format+end+1:]
					header = nil
					stripHeader = false
				}
				if data = lines.take(data); len(data) > 0 {
					if _, e := w.Write(data); e != nil {
						return true
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
				if len(lines.part) > 1<<20 {
					return cut()
				}
				continue
			}
			if err != nil && err != io.EOF {
				return cut()
			}
		}
		s.mu.Lock()
		done := r != nil && s.cur == r && r.finished && !s.pendingStart && s.resumeAt < 0
		failed := done && r.err != nil && !r.stopped
		s.mu.Unlock()
		if failed {
			return cut()
		}
		if done {
			_, _ = w.Write(lines.part)
			return true
		}
		select {
		case <-req.Context().Done():
			return cut()
		case <-ticker.C:
		case <-keepalive.C:
			if _, err := io.WriteString(w, "\n"); err != nil {
				return true
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}
