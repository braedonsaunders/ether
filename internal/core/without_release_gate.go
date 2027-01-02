package core

import "context"

type unreleasedKey struct{}

// WithUnreleased has a viewer's rules judge a film without asking whether it is out.
// Their ratings, libraries and hidden titles still count. Keep asks so for a film that
// somebody waits for.
func WithUnreleased(ctx context.Context) context.Context {
	return context.WithValue(ctx, unreleasedKey{}, true)
}

// Unreleased reports whether ctx was made by WithUnreleased.
func Unreleased(ctx context.Context) bool {
	on, _ := ctx.Value(unreleasedKey{}).(bool)
	return on
}
