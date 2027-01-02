package sessions

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/authhdr"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/mediacheck"
)

// maxLinksOfOne is how many links to one stream are known without the database.
const maxLinksOfOne = 8

func (s *brokerSession) readBy(link string) {
	if slices.Contains(s.lazyKeys, link) {
		return
	}
	if len(s.lazyKeys) >= maxLinksOfOne {
		s.lazyKeys = slices.Delete(s.lazyKeys, 0, 1)
	}
	s.lazyKeys = append(s.lazyKeys, link)
}

func (b *Broker) ForgetPieces(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.sessions {
		if s.public.ViewerID == id {
			s.piece.Forget()
		}
	}
}
func (b *Broker) Piece(r *http.Request) (*mediacheck.Play, string) {
	p := r.URL.Path
	var protocol frontend.Protocol
	switch name, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/"); name {
	case "silo", "vela", "jellyfin", "emby", "xtream", "stremio", "m3u":
		protocol, p = frontend.Protocol(name), strings.TrimPrefix(p, "/"+name)
	}
	var id, grant, credential, item string
	video := strings.HasPrefix(strings.ToLower(p), "/videos/")
	silo := strings.HasPrefix(p, "/api/v2/stream/") || strings.HasPrefix(p, "/api/v2/playback/transcode/")
	lazy := strings.HasPrefix(p, frontend.LazyStreamPathPrefix) || strings.HasPrefix(p, "/sessions/lineup/")
	switch {
	case strings.HasPrefix(p, "/sessions/media/"):
		parts := strings.SplitN(strings.TrimPrefix(p, "/sessions/media/"), "/", 3)
		if len(parts) != 3 || !sessionResource(parts[0], parts[2]) {
			return nil, ""
		}
		id, grant = parts[0], parts[1]
	case silo:
		id, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(p, "/api/v2/stream/"), "/api/v2/playback/transcode/"), "/")
	case video:
		_, tail, _ := strings.Cut(p[1:], "/")
		item, tail, _ = strings.Cut(tail, "/")
		name, _, _ := strings.Cut(strings.ToLower(tail), "/")
		q := r.URL.Query()
		id, grant = q.Get("PlaySessionId"), q.Get("MediaGrant")
		if named := route.Query(q, "PlaySessionId"); id == "" && len(named) == 1 {
			id = named[0] // apps spell the name in their own way
		}
		if protocol != "emby" && len(id) == 36 && strings.Count(id, "-") == 4 {
			id = strings.ToLower(strings.ReplaceAll(id, "-", ""))
		}
		if name == "stream" || strings.HasPrefix(name, "stream.") {
			credential = authhdr.MediaBrowserToken(r)
		} else if name != "hls1" && name != "main.m3u8" && name != "master.m3u8" {
			return nil, ""
		}
	case lazy:
		token, tail, _ := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(p, frontend.LazyStreamPathPrefix), "/sessions/lineup/"), "/")
		var channel string
		if strings.HasPrefix(p, "/sessions/lineup/") {
			channel, tail, _ = strings.Cut(tail, "/")
		}
		if !validLazyTail(tail) {
			return nil, ""
		}
		credential = lazyHash(token) + "/" + channel
	default:
		return nil, ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if lazy {
		for _, s := range b.sessions {
			if slices.Contains(s.lazyKeys, credential) {
				id = s.public.ID
				break
			}
		}
	}
	s := b.sessions[id]
	if s == nil || s.playID == "" || !s.live && s.format == "" || protocol != "" && s.public.Protocol != protocol {
		return nil, ""
	}
	if silo {
		token, ok := authhdr.Bearer(r.Header.Get("Authorization"))
		if !ok || s.public.Protocol != "silo" || s.public.Device.ID != r.Header.Get("X-Silo-Device-Id") {
			return nil, ""
		}
		credential = token + "\x00" + r.Header.Get("X-Profile-Id")
	}
	if video && (s.public.Protocol != "jellyfin" && s.public.Protocol != "emby" || !mediaBrowserHLSItemMatches(s.public, item)) {
		return nil, ""
	}
	if credential == "" && grant != "" && grant == s.grant {
		credential = grant
	}
	return s.keptAnswers(), credential
}

// keptAnswers are those of the play the session has now. The caller holds the broker's lock.
func (s *brokerSession) keptAnswers() *mediacheck.Play {
	if s.piece == nil || s.piecePlay != s.playID {
		s.piecePlay, s.piece = s.playID, new(mediacheck.Play)
	}
	return s.piece
}

// RunningPart is what the play of an original file keeps, or nil once this server
// doesn't send it any more. Plex apps read such a file by an address that names no play.
func (b *Broker) RunningPart(id, source string) *mediacheck.Play {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil || s.live || s.distributed || source == "" || s.playID != source {
		return nil
	}
	return s.keptAnswers()
}

// KeepPart gives a play that keeps nothing yet the answers of its first read.
func (b *Broker) KeepPart(id, source string, kept *mediacheck.Play) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.sessions[id]; s != nil && kept != nil && s.playID == source && s.piecePlay != source {
		s.piecePlay, s.piece = source, kept
	}
}

// PartRefusal says why the viewer may not go on reading that play, or nil.
func (b *Broker) PartRefusal(ctx context.Context, viewer *core.Viewer, id, source string, remote bool) error {
	b.mu.Lock()
	s := b.sessions[id]
	if s == nil || s.playID != source {
		b.mu.Unlock()
		return core.ErrNotFound
	}
	running := *s
	b.mu.Unlock()
	running.caps.Remote = remote
	err := b.mediaRefusal(ctx, viewer, &running)
	if err != nil && policyUnanswered(err) {
		return core.PlaybackPolicyUnavailable
	}
	return err
}

// RunningFile is the address of the original file that a running play of this
// viewer and device reads on this server. A piece of it needs no other look for
// its session: whether the viewer may still watch is asked where it is served.
func (b *Broker) RunningFile(ctx context.Context, a frontend.SessionAccess, id string, item core.RatingKey, version string) (string, bool) {
	if !mediacheck.Marked(ctx) || a.Viewer == nil || a.Device.ID == "" || b.isKindKey(item) {
		return "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.sessions[id]
	if s == nil || s.live || s.distributed || s.playID == "" || s.format != frontend.StreamDirect {
		return "", false
	}
	p := s.public
	if p.StaticRead || p.Protocol != a.Protocol || p.ViewerID != a.Viewer.ID || p.Device.ID != a.Device.ID || p.Item != item ||
		!strings.HasPrefix(p.MediaPath, "/sessions/media/") || !strings.HasSuffix(p.MediaPath, "/file") {
		return "", false
	}
	if !s.matchesMediaSource(version, false) {
		return "", false // another cut of the title: the whole way finds or refuses it
	}
	return p.MediaPath, true
}
