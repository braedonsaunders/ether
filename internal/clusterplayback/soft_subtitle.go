package clusterplayback

import (
	"bytes"
	"context"
	"net/http"
	"time"
)

type softSubtitles interface {
	ServeSoftSubtitle(http.ResponseWriter, *http.Request, int) bool
}

// ServeSoftSubtitle relays the selected track's text from the server that
// converts. It is one answer as long as the film: when that server is lost, it
// goes on from the conversion here, without what the app already has. Another
// track is not in the conversion, and saying so is no loss.
func (s *controlledSession) ServeSoftSubtitle(w http.ResponseWriter, q *http.Request, index int) bool {
	if local := s.localFallbackSession(); local != nil {
		sub, ok := local.(softSubtitles)
		return ok && sub.ServeSoftSubtitle(w, q, index)
	}
	if s.Session == nil || !s.carriesSoftSubtitle(index) {
		return false
	}
	out := &textRelay{ResponseWriter: w, sent: map[string]bool{}}
	// A server that froze never ends its answer; the takeover ends it.
	ctx, cancel := context.WithCancel(q.Context())
	defer cancel()
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if s.localFallbackSession() != nil {
					cancel()
					return
				}
			}
		}
	}()
	served, lost := s.Session.RelaySoftSubtitle(out, q.WithContext(ctx), index)
	local := s.localFallbackSession()
	if q.Context().Err() != nil || !lost && local == nil {
		return served
	}
	if local == nil && s.canRecoverUnbufferedOnDemand() {
		local, _ = s.r.recoverUnbufferedByID(q.Context(), s.ID())
	}
	sub, ok := local.(softSubtitles)
	if !ok {
		return served
	}
	out.goOn()
	return sub.ServeSoftSubtitle(out, q, index) || served
}

func (s *controlledSession) carriesSoftSubtitle(index int) bool {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	x := s.r.executions[s.ID()]
	if x == nil || x.initial == nil {
		return false
	}
	selected := x.initial.request.SoftSubtitleStream
	return selected != nil && *selected == index
}

// textRelay passes an ASS stream on by whole lines, so that a second
// conversion can go on with it: what the first one sent is not sent again.
type textRelay struct {
	http.ResponseWriter
	part    []byte
	sent    map[string]bool // the lines of text the app has
	resumed bool
}

func (t *textRelay) goOn() { t.part, t.resumed = nil, true }

func (t *textRelay) WriteHeader(status int) {
	if !t.resumed {
		t.ResponseWriter.WriteHeader(status)
	}
}

func (t *textRelay) Write(p []byte) (int, error) {
	t.part = append(t.part, p...)
	for {
		end := bytes.IndexByte(t.part, '\n')
		if end < 0 {
			return len(p), nil
		}
		line := t.part[:end+1]
		t.part = t.part[end+1:]
		if bytes.HasPrefix(line, []byte("Dialogue:")) {
			if t.sent[string(line)] {
				continue
			}
			t.sent[string(line)] = true
		} else if t.resumed && len(bytes.TrimSpace(line)) > 0 {
			continue // the second conversion's header
		}
		if _, err := t.ResponseWriter.Write(line); err != nil {
			return 0, err
		}
	}
}

func (t *textRelay) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
