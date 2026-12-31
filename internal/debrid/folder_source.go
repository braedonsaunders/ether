package debrid

import "github.com/braedonsaunders/ether/internal/webfolder"

// folderLink is what a payload knows about the library folder of its film. It
// has the login, so it stays in memory: Payload.Encode doesn't see it.
type folderLink struct {
	grant   webfolder.Grant
	version string // of the folder's file, so that bytes of an older one are never used
}
