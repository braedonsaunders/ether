package core

import (
	"context"
	"sync"
)

type (
	titleAdmissionsKey struct{}
	titleAdmission     struct {
		viewer int64
		key    RatingKey
	}
)

// WithTitleAdmissions has a request remember which titles were opened for whom, so that
// starting to play one does not ask the same again.
func WithTitleAdmissions(ctx context.Context) context.Context {
	return context.WithValue(ctx, titleAdmissionsKey{}, new(sync.Map))
}

// AdmitTitle records that a title was opened for a viewer, or may start for them: the rules
// of the catalogue let them. The record ends with the request. What one request goes on
// with, such as a long stream that opens its source again or a disc that tries another
// release, is the same start.
func AdmitTitle(ctx context.Context, viewer *User, key RatingKey) {
	if m, ok := ctx.Value(titleAdmissionsKey{}).(*sync.Map); ok && viewer != nil {
		m.Store(titleAdmission{viewer.ID, key}, true)
	}
}

func TitleAdmitted(ctx context.Context, viewer *User, key RatingKey) bool {
	m, ok := ctx.Value(titleAdmissionsKey{}).(*sync.Map)
	if !ok || viewer == nil {
		return false
	}
	_, ok = m.Load(titleAdmission{viewer.ID, key})
	return ok
}
