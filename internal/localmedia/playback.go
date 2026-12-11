package localmedia

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// multiFileSource is a core.MediaSource over several files read as
// one byte stream: stacked parts (cd1/cd2) and disc-folder features
// play as one item in every frontend, concatenated at the stream
// layer. Byte concatenation is exact for MPEG-TS/PS parts and disc
// clips; for other containers the session probe still describes the
// first part and playback of later parts depends on the demuxer.
type multiFileSource struct {
	files     []*os.File
	ends      []int64 // cumulative end offset per file
	size      int64
	name      string
	releaseID string

	mu     sync.Mutex
	failed bool
	onFail func()
}

var _ core.MediaSource = (*multiFileSource)(nil)

func openMultiFileSource(paths []string, name, releaseID string, onFail func()) (*multiFileSource, error) {
	s := &multiFileSource{name: name, releaseID: releaseID, onFail: onFail}
	for _, p := range paths {
		f, err := os.Open(p) //nolint:gosec // owner-configured root + validated relpath
		if err != nil {
			_ = s.Close()
			return nil, core.ErrNotAvailable
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			_ = f.Close()
			_ = s.Close()
			return nil, core.ErrNotAvailable
		}
		s.files = append(s.files, f)
		s.size += fi.Size()
		s.ends = append(s.ends, s.size)
	}
	if len(s.files) == 0 || s.size <= 0 {
		_ = s.Close()
		return nil, core.ErrNotAvailable
	}
	return s, nil
}

func (s *multiFileSource) noteFail() {
	s.mu.Lock()
	first := !s.failed
	s.failed = true
	cb := s.onFail
	s.mu.Unlock()
	if first && cb != nil {
		cb()
	}
}

func (s *multiFileSource) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("localmedia: negative offset")
	}
	if off >= s.size {
		return 0, io.EOF
	}
	// Binary search for the file holding off.
	lo, hi := 0, len(s.ends)
	for lo < hi {
		mid := (lo + hi) / 2
		if off < s.ends[mid] {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	idx := lo
	var start int64
	if idx > 0 {
		start = s.ends[idx-1]
	}
	n, err := s.files[idx].ReadAt(p, off-start)
	if err != nil && !errors.Is(err, io.EOF) {
		s.noteFail()
		return n, fmt.Errorf("%w: local file read failed", core.ErrSourceUnavailable)
	}
	if int64(n) < int64(len(p)) && off+int64(n) < s.size {
		// Spill into the next part.
		m, rerr := s.ReadAt(p[n:], off+int64(n))
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return n + m, rerr
		}
		n += m
		if int64(n) < int64(len(p)) {
			return n, io.EOF
		}
		return n, nil
	}
	if off+int64(n) >= s.size && int64(n) < int64(len(p)) {
		return n, io.EOF
	}
	return n, nil
}

func (s *multiFileSource) Size() int64       { return s.size }
func (s *multiFileSource) Name() string      { return s.name }
func (s *multiFileSource) ReleaseID() string { return s.releaseID }
func (s *multiFileSource) Close() error {
	var err error
	for _, f := range s.files {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}

// NoteFileUnreadable marks a file's root offline after a playback
// read or open failure (spec item 5: offline deletes nothing). The
// next successful scan marks it online again. It lets mid-play
// failover stop offering this root's files at once, instead of
// retrying a dead disk for every alternate.
func (s *Service) NoteFileUnreadable(ctx context.Context, fileID int64) error {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE local_roots
		SET online=0, offline_reason='drive offline', updated_at=?
		WHERE id=? AND online<>0`, s.now().Unix(), f.RootID)
	return err
}

func (s *Service) failHook(fileID int64) func() {
	return func() {
		ctx := context.Background()
		if err := s.NoteFileUnreadable(ctx, fileID); err != nil {
			s.log.DebugContext(ctx, "could not mark local root offline", "file", fileID, "err", err)
		}
	}
}

// OpenSource opens a local file as a playback source: a single file
// (including .iso images, expanded downstream), stacked parts as
// one stream, or a disc folder's main feature. A read failure mid-
// play is reported as core.ErrSourceUnavailable and marks the root
// offline, so the playback manager fails over to a streaming
// release the way it does for a dead debrid link. .strm files are
// refused here: they are links, resolved at prepare time only.
func (s *Service) OpenSource(ctx context.Context, fileID int64, releaseID string) (core.MediaSource, error) {
	full, _, f, err := s.AbsolutePath(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if f.Kind == KindStrm {
		return nil, core.ErrNotAvailable
	}
	hook := s.failHook(fileID)
	if f.Kind == KindDisc && IsDiscFolderPath(full) {
		files, name, err := DiscFeatureFiles(full)
		if err != nil {
			hook()
			return nil, err
		}
		return openMultiFileSource(files, name, releaseID, hook)
	}
	parts, err := s.PartsOf(ctx, fileID)
	if err == nil && len(parts) > 1 {
		root, rerr := s.GetRoot(ctx, f.RootID)
		if rerr != nil {
			return nil, rerr
		}
		paths := make([]string, 0, len(parts))
		for _, rel := range parts {
			paths = append(paths, filepath.Join(root.Path, filepath.FromSlash(rel)))
		}
		return openMultiFileSource(paths, path.Base(f.RelPath), releaseID, hook)
	}
	file, err := os.Open(full) //nolint:gosec // owner-configured root + validated relpath
	if err != nil {
		hook()
		return nil, core.ErrNotAvailable
	}
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = file.Close()
		hook()
		return nil, core.ErrNotAvailable
	}
	return &singleFileSource{multiFileSource: multiFileSource{
		files: []*os.File{file}, ends: []int64{fi.Size()}, size: fi.Size(),
		name: path.Base(f.RelPath), releaseID: releaseID, onFail: hook,
	}, file: file}, nil
}

// singleFileSource also satisfies core.LocalFileSource, which the
// session layer uses for change detection and direct file inputs.
type singleFileSource struct {
	multiFileSource
	file *os.File
}

var _ core.LocalFileSource = (*singleFileSource)(nil)

func (s *singleFileSource) LocalFile() *os.File { return s.file }

// OpenSourceGUID opens the source named by a "local-file:<id>" GUID.
func (s *Service) OpenSourceGUID(ctx context.Context, guid, releaseID string) (core.MediaSource, error) {
	id, ok := ParseGUID(guid)
	if !ok {
		return nil, core.ErrNotAvailable
	}
	return s.OpenSource(ctx, id, releaseID)
}

// External subtitle formats Ether can serve as timed text. Image-
// based sidecars (.sup, .idx/.sub) are not offered as external text
// tracks.
var textSidecarExts = map[string]string{
	".srt": "srt", ".vtt": "webvtt", ".ass": "ass", ".ssa": "ssa", ".sub": "sub",
}

// SidecarRefPrefix namespaces native local-file sidecar subtitle
// ids inside the subtitle service's ExternalURL space:
// "ether-subtitle:localfile-<file id>-<sidecar index>".
const SidecarRefPrefix = "localfile-"

// SidecarRef builds the subtitle-service id for one stored sidecar.
func SidecarRef(fileID int64, index int) string {
	return fmt.Sprintf("%s%d-%d", SidecarRefPrefix, fileID, index)
}

// ParseSidecarRef reads a SidecarRef back.
func ParseSidecarRef(ref string) (fileID int64, index int, ok bool) {
	rest, cut := strings.CutPrefix(ref, SidecarRefPrefix)
	if !cut {
		return 0, 0, false
	}
	_, err := fmt.Sscanf(rest, "%d-%d", &fileID, &index)
	return fileID, index, err == nil && fileID > 0 && index >= 0
}

// SidecarStreams returns a file's stored text sidecars as external
// subtitle streams (spec item 7), with language and forced/SDH
// flags, in the same shape provider sidecars take. Indexes count
// only offered (text) sidecars; OpenSidecar uses the same order.
func (s *Service) SidecarStreams(ctx context.Context, fileID int64) ([]core.StreamInfo, error) {
	sidecars, err := s.SidecarsOf(ctx, fileID)
	if err != nil {
		return nil, err
	}
	var out []core.StreamInfo
	for _, sc := range sidecars {
		codec, ok := textSidecarExts[strings.ToLower(path.Ext(sc.RelPath))]
		if !ok {
			continue
		}
		st := core.StreamInfo{
			Type: "subtitle", Codec: codec, Language: sc.Language,
			Title: path.Base(sc.RelPath), Forced: sc.Forced, Default: sc.Default,
			External: true, ExternalURL: "ether-subtitle:" + SidecarRef(fileID, len(out)),
			ProviderTitle: "Local files",
		}
		if sc.SDH {
			hi := true
			st.HearingImpaired = &hi
		}
		out = append(out, st)
	}
	return out, nil
}

// OpenSidecar opens one offered sidecar's bytes by file id and
// offered index (see SidecarStreams).
func (s *Service) OpenSidecar(ctx context.Context, fileID int64, index int) ([]byte, string, error) {
	sidecars, err := s.SidecarsOf(ctx, fileID)
	if err != nil {
		return nil, "", err
	}
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return nil, "", err
	}
	root, err := s.GetRoot(ctx, f.RootID)
	if err != nil {
		return nil, "", err
	}
	if !root.Online || !f.MissingSince.IsZero() {
		return nil, "", ErrRootOffline
	}
	n := -1
	for _, sc := range sidecars {
		codec, ok := textSidecarExts[strings.ToLower(path.Ext(sc.RelPath))]
		if !ok {
			continue
		}
		n++
		if n != index {
			continue
		}
		full := filepath.Join(root.Path, filepath.FromSlash(sc.RelPath))
		data, err := os.ReadFile(full) //nolint:gosec // owner-configured root + validated relpath
		if err != nil {
			return nil, "", core.ErrNotAvailable
		}
		return data, codec, nil
	}
	return nil, "", ErrNotFound
}

// TitleSidecarStreams returns the external subtitle streams of
// every matched local file for one title (movie: season<0), for the
// frontend sidecar catalog. Indexed reads only.
func (s *Service) TitleSidecarStreams(ctx context.Context, id TitleIdentity, season, episode int) ([]core.StreamInfo, error) {
	rels, err := s.LocalReleases(ctx, id, season, episode)
	if err != nil {
		return nil, err
	}
	var out []core.StreamInfo
	for _, rel := range rels {
		fileID, ok := ParseGUID(rel.GUID)
		if !ok {
			continue
		}
		streams, err := s.SidecarStreams(ctx, fileID)
		if err != nil {
			return nil, err
		}
		out = append(out, streams...)
	}
	return out, nil
}

// NextEpisodeFile returns the matched local file for the episode
// right after a file's last episode in the same season, for lazy
// next-episode preparation while the current episode plays.
func (s *Service) NextEpisodeFile(ctx context.Context, fileID int64) (File, bool, error) {
	f, err := s.GetFile(ctx, fileID)
	if err != nil {
		return File{}, false, err
	}
	if f.MatchKind != "episode" || len(f.Episodes) == 0 {
		return File{}, false, nil
	}
	last := f.Episodes[len(f.Episodes)-1]
	id := TitleIdentity{Key: f.TitleKey, TMDB: f.TMDB, IMDB: f.IMDB, TVDB: f.TVDB, AniDB: f.AniDB}
	rels, err := s.LocalReleases(ctx, id, last.Season, last.Episode+1)
	if err != nil || len(rels) == 0 {
		return File{}, false, err
	}
	nextID, ok := ParseGUID(rels[0].GUID)
	if !ok {
		return File{}, false, nil
	}
	next, err := s.GetFile(ctx, nextID)
	return next, err == nil, err
}
