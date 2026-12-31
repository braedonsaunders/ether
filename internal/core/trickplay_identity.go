package core

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

const LocalTrickplayCachePrefix = "preview-local-"

// LinkedSource is a title of the owner's folder whose bytes come from elsewhere, as
// a .strm file's do. LinkRevision names what the link leads to, or nothing. It is
// good enough for thumbnails. SourceRevision stays empty for such a title.
type LinkedSource interface{ LinkRevision() string }

// TrickplayCacheKey binds preview work to the selected item, release and
// opened source member. An expired local revision is not safe to serve.
func TrickplayCacheKey(s *PlaySession) string {
	if s == nil || s.Resolution == nil {
		return ""
	}
	release := s.Resolution.Release.ID
	if release == "" {
		return ""
	}
	// A logical-only adapter still has item/version scope even without an
	// opened member revision. Opened sources must provide their verified revision.
	revision := "logical"
	prefix := "preview-"
	if s.Source != nil {
		revision = SourceRevision(s)
		if _, local := SourceNow(s.Source).(LocalFileSource); local {
			prefix = LocalTrickplayCachePrefix
		} else if linked, ok := s.Source.(LinkedSource); ok && revision == "" && strings.HasPrefix(s.Source.ReleaseID(), "local:") {
			revision = linked.LinkRevision()
		}
		if remote, ok := s.Source.(interface{ SourceRevision() string }); ok {
			revision = remote.SourceRevision()
		}
	}
	if revision == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(strconv.FormatInt(int64(s.Key), 10) + "\x00" + release + "\x00" + revision))
	return prefix + hex.EncodeToString(sum[:16])
}
