package core

import "context"

// ClosedLocalFiles names, of "local-file:" GUIDs, the files that user may not
// open, by the rule that opening them applies.
type ClosedLocalFiles func(ctx context.Context, user *User, guids []string) map[string]bool

// Limits reports whether user has to be asked about files at all. A viewer
// with every library has not.
func (closed ClosedLocalFiles) Limits(ctx context.Context, user *User) bool {
	if closed == nil || user == nil {
		return false
	}
	_, restricted := CatalogViewerAllowedLibraries(WithCatalogViewer(ctx, user))
	return restricted
}

// Usable is the rule for a copy kept from an earlier request (a resume record,
// a saved version choice, observed facts): a file of the owner's Local folders
// counts only while user may open it. What was kept stays kept.
func (closed ClosedLocalFiles) Usable(ctx context.Context, user *User, r Release) bool {
	return !r.OwnLocalFile() || !closed.Limits(ctx, user) || !closed(ctx, user, []string{r.GUID})[r.GUID]
}
