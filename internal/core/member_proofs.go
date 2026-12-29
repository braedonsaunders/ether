package core

import "context"

type missingMembersKey struct{}

// WithMissingMembers has a check of a collection's members (CheckMembersBatch) tell which of
// the wanted titles are not its members, or not the viewer's, and hold for the others. A
// list from before is shown without them. Without it one of them fails the whole check.
func WithMissingMembers(ctx context.Context, missing func(collection, title RatingKey)) context.Context {
	return context.WithValue(ctx, missingMembersKey{}, missing)
}

// MissingMembers returns what WithMissingMembers set, or nil.
func MissingMembers(ctx context.Context) func(collection, title RatingKey) {
	missing, _ := ctx.Value(missingMembersKey{}).(func(collection, title RatingKey))
	return missing
}
