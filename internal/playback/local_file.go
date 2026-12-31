package playback

import (
	"context"
	"os"

	"github.com/braedonsaunders/ether/internal/core"
)

// from is the source that the bytes come from now. A film from the web address
// of its folder can go back to the folder's file, which then answers for itself.
func (g *generation) from() core.MediaSource { return core.SourceNow(g.src) }

// folderContext opens a film of a library folder for the session. A download
// reads the folder itself, not its web address: a mount may keep what it loads.
func (s *session) folderContext(ctx context.Context) context.Context {
	if s.caps.Download || s.caps.OriginalDownload || s.offlineOriginal != nil {
		return core.WithFolderOnly(ctx)
	}
	return ctx
}

// WithLocalFile calls use with the open local file behind a current loopback
// input URL. A film that is read from the web address of its folder has its file
// opened for this. It reports false for remote, multi-file and ended sources.
func (m *Manager) WithLocalFile(input string, use func(*os.File)) bool {
	g := m.generationFor(input)
	if g == nil || !g.acquire() {
		return false
	}
	defer g.release()
	ctx := g.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	found := false
	_ = core.InFolder(ctx, g.src, func(src core.MediaSource) error {
		if local, ok := src.(core.LocalFileSource); ok {
			found = true
			use(local.LocalFile())
		}
		return nil
	})
	return found
}
