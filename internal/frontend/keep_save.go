package frontend

import (
	"context"
	"net/http"
	"time"
)

// saveLimit only guards against hanging. A server on a slow disk can stand
// still for over half a minute.
const saveLimit = 5 * time.Minute

// KeepSave lets a request that saves something for a viewer run to its end,
// also when the app has given up waiting and left. Call it before the first
// read, and the cancel function when the request is answered.
func KeepSave(r *http.Request) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), saveLimit)
	return r.WithContext(ctx), cancel
}
