package plex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	kitimages "github.com/braedonsaunders/ether/internal/frontend/kit/images"
	"github.com/braedonsaunders/ether/internal/frontend/kit/libpath"
	"github.com/braedonsaunders/ether/internal/frontend/kit/mediasafety"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reading"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

// A photo of a plugin library is a picture file: it has no duration, no sound
// and no versions, and looking at it is no playback.

const photoReadLimit = 64 << 20

var pluginPhotoPartRe = regexp.MustCompile(`^/library/parts/(\d+)(?:/|$)`)

func (s *Server) isPluginPhoto(ctx context.Context, t *frontend.Title) bool {
	return t != nil && t.Key.IsPluginKey() && t.Type != frontend.TypeShow && t.Type != frontend.TypeSeason &&
		s.plexTypeFor(ctx, t) == plexBasePhoto
}

// photoMedia is the Media of a photo. Before its plugin was asked for the file, its
// type isn't known and it counts as a JPEG.
func (s *Server) photoMedia(ctx context.Context, pr *Request, t *frontend.Title, library string, stamp int64, ask bool) model.Media {
	var info frontend.MediaInfo
	if source, ok := s.svc().variants.(frontend.VersionSlots); ok && ask {
		req := frontend.ResolveRequest{Title: t, Client: s.clientCapsForKey(pr, t.Key), User: pr.User}
		if versions, err := source.VersionSlots(ctx, req, frontend.MaxVariants, true); err == nil && len(versions) > 0 {
			info = versions[0].Info
		}
	}
	format, id := photoFormat(info.Container), int64(t.Key)
	m := model.Media{ID: id, Container: format}
	if v := info.Video(); v != nil && !info.Estimated {
		m.Width, m.Height = v.Width, v.Height
		if v.Height > 0 {
			m.AspectRatio = plexAspectRatio(*v)
		}
	}
	key := mediaPartKey(id, stamp, frontend.MediaInfo{Container: format})
	m.Part = []model.Part{{ID: id, Key: key, File: libpath.MediaFile(t, library, "", format), Size: info.Size, Container: format}}
	return m
}

// photoFormat is the file type of a picture. FFmpeg names its picture readers
// "png_pipe", "jpeg_pipe" and so on.
func photoFormat(container string) string {
	switch format := strings.TrimSuffix(strings.ToLower(container), "_pipe"); format {
	case "png", "webp", "gif", "heic", "avif", "bmp", "tiff":
		return format
	}
	return "jpeg"
}

// openPluginPhoto opens the file of a photo that the caller has authorized.
func (s *Server) openPluginPhoto(ctx context.Context, pr *Request, t *frontend.Title) (*frontend.KindMedia, error) {
	streams := s.getHost().KindStreams
	if streams == nil {
		return nil, frontend.ErrNotAvailable
	}
	media, err := streams.OpenKind(frontend.WithExplicitPlay(ctx), pr.User, t.Key, reading.AcceptPatterns)
	if err != nil {
		return nil, err
	}
	if !reading.StreamReady(media) {
		if media != nil && media.Closer != nil {
			media.Closer.Close()
		}
		return nil, frontend.ErrNotAvailable
	}
	return media, nil
}

// photoContentType goes by the file itself. What a browser would run instead of
// draw (an SVG, a page) is never named as such.
func photoContentType(head []byte, declared string) string {
	if ct := http.DetectContentType(head); strings.HasPrefix(ct, "image/") {
		return ct
	}
	if len(head) >= 12 && string(head[4:8]) == "ftyp" {
		switch string(head[8:12]) {
		case "heic", "heix", "mif1":
			return "image/heic"
		case "avif":
			return "image/avif"
		}
	}
	declared, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(declared)), ";")
	if strings.HasPrefix(declared, "image/") && declared != "image/*" && !strings.Contains(declared, "svg") {
		return declared
	}
	return "application/octet-stream"
}

// servePluginPhoto answers a read of the photo's own file.
func (s *Server) servePluginPhoto(w http.ResponseWriter, r *http.Request, pr *Request, t *frontend.Title) {
	media, err := s.openPluginPhoto(r.Context(), pr, t)
	if err != nil {
		s.writePartErr(w, r, pr, err)
		return
	}
	defer media.Closer.Close()
	size := media.Size
	if size == 0 { // the source doesn't say
		size = photoReadLimit
	}
	file := io.NewSectionReader(media.ReaderAt, 0, size)
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		s.writePartErr(w, r, pr, err)
		return
	}
	mediasafety.SetHeaders(w)
	w.Header().Set("Content-Type", photoContentType(head[:n], media.MIME))
	w.Header().Set("Cache-Control", "private, no-cache")
	if media.Size == 0 {
		if r.Method != http.MethodHead {
			_, _ = file.Seek(0, io.SeekStart)
			_, _ = io.Copy(w, file)
		}
		return
	}
	http.ServeContent(w, r, "", time.Time{}, file)
}

// servePhotoPart draws the photo in the size that the app asks for.
func (s *Server) servePhotoPart(w http.ResponseWriter, r *http.Request, key frontend.RatingKey) {
	ctx, pr := r.Context(), FromContext(r.Context())
	if pr.User == nil {
		writeHTTPError(w, http.StatusUnauthorized)
		return
	}
	t, err := s.metadataTitle(ctx, pr, key)
	if err != nil || !s.isPluginPhoto(ctx, t) || !s.pluginAwarePlayable(ctx, pr.User, t) {
		writeHTTPError(w, http.StatusNotFound)
		return
	}
	if policy, ok := s.policy().(frontend.PlaybackAccessPolicy); ok &&
		frontend.PlaybackAccessError(policy, pr.User, pr.ClientCaps(0).Remote, s.now()) != nil {
		writeHTTPError(w, http.StatusForbidden)
		return
	}
	media, err := s.openPluginPhoto(ctx, pr, t)
	if err != nil {
		s.log.Info("photo failed to open", "key", key, "err", s.logReason(pr, err))
		writeHTTPError(w, http.StatusBadGateway)
		return
	}
	defer media.Closer.Close()
	data, err := io.ReadAll(io.NewSectionReader(media.ReaderAt, 0, photoReadLimit+1))
	if err != nil || len(data) == 0 || len(data) > photoReadLimit {
		writeHTTPError(w, http.StatusBadGateway)
		return
	}
	contentType := photoContentType(data, media.MIME)
	switch {
	case s.tryWritePluginImageBytes(w, r, data, contentType):
	case strings.HasPrefix(contentType, "image/"):
		// It can't be drawn anew here: an iPhone's HEIC, or more pixels than the
		// budget. An app may still be able to show the file itself.
		writeArtworkBytes(w, r, data, contentType, kitimages.Revalidate)
	default:
		writeHTTPError(w, http.StatusBadGateway)
	}
}

// pluginPhotoPart is the plugin item whose file a picture request names.
func pluginPhotoPart(name string) (frontend.RatingKey, bool) {
	m := pluginPhotoPartRe.FindStringSubmatch(path.Clean(name))
	if m == nil {
		return 0, false
	}
	key, err := frontend.ParseRatingKey(m[1])
	return key, err == nil && key.IsPluginKey()
}
