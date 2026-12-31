package webfolder

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// Grant is an address for as long as its setting stays as it is. Every change by
// the owner ends all grants of the folder, so that nothing uses a login or an
// address that was taken away.
type Grant struct {
	Address
	Number int64           // of the setting, another one after every change
	Until  context.Context // nil is a grant without an end
}

// Ended reports that the setting has changed. It is asked right before every
// request.
func (g Grant) Ended() bool { return g.Until != nil && g.Until.Err() != nil }

// File is a film below the address of its library folder, whose size and start
// are known to be those of the folder's file.
type File struct {
	Grant     Grant
	Rel       string // below the address
	Name      string // in the library
	ReleaseID string
	Size      int64
	Start     *Piece            // of the film, which had the right first bytes
	Tail      *Piece            // the film's end; nil without one
	Identity  core.FileIdentity // of the folder's file
	// Open opens the folder's file beside the play. It fails if that isn't the
	// same film any more.
	Open func(context.Context) (core.MediaSource, error)
	// Left is told once if the play went back to the folder because the address
	// was slow or failed.
	Left func(why error)
	// Stayed is told once if the play ends and the address delivered to the end.
	Stayed func()
}
