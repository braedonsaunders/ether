package debrid

import (
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/releasename"
)

var (
	// sideFiles come with a video, an album or a book and are none.
	sideFiles = map[string]bool{".srt": true, ".ass": true, ".ssa": true, ".sub": true, ".idx": true, ".sup": true, ".vtt": true, ".smi": true,
		".nfo": true, ".txt": true, ".sfv": true, ".md5": true, ".url": true}
	pictureFiles = map[string]bool{".jpg": true, ".jpeg": true, ".png": true}
)

// besideVideo reports a file that comes with a video and is none. Anything else may be one.
func besideVideo(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	return sideFiles[ext] || pictureFiles[ext]
}

// noContent reports a file that nobody restores a torrent for: a side file or
// a program. Pictures are content, and so are a .sub, which may belong to a CD
// image, and the programs of a Blu-ray's menus (.jar in BDMV/JAR). The files of a
// torrent have their own names, so only the extension counts: x.com.001 is a
// volume of an archive, and none may be missing.
func noContent(p string) bool {
	p = strings.ToLower(keepPath(p))
	switch ext := path.Ext(p); {
	case ext == ".sub", ext == ".jar" && strings.Contains("/"+p, "/bdmv/jar/"):
		return false
	default:
		return sideFiles[ext] || releasename.IsExecutableFile("a"+ext)
	}
}
