package frontend

import "context"

type sectionHubScopeKey struct{}

type SectionHubScope struct {
	Library      LibraryID
	Media        MediaType
	GateRevision string
	SharedGate   bool
}

// WithSectionHubScope supplies the library and media whose revisions a
// section response uses. Detached refreshes restore the same scope.
func WithSectionHubScope(ctx context.Context, scope SectionHubScope) context.Context {
	return context.WithValue(ctx, sectionHubScopeKey{}, scope)
}

func SectionHubScopeFrom(ctx context.Context) SectionHubScope {
	scope, _ := ctx.Value(sectionHubScopeKey{}).(SectionHubScope)
	return scope
}

type omitHomeAvailabilityRevisionKey struct{}

// WithoutHomeAvailabilityRevision limits a revision read to the inputs used
// by a library genre shelf. Home's separate availability rows are not part
// of this shelf's membership.
func WithoutHomeAvailabilityRevision(ctx context.Context) context.Context {
	return context.WithValue(ctx, omitHomeAvailabilityRevisionKey{}, true)
}

func OmitHomeAvailabilityRevision(ctx context.Context) bool {
	omit, _ := ctx.Value(omitHomeAvailabilityRevisionKey{}).(bool)
	return omit
}
