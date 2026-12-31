package webfolder

import (
	"context"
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
