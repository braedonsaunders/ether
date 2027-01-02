package core

import "context"

type readerLanguageKey struct{}

// WithReaderLanguage records the language preference a client sent with its
// request, for text the server writes into the response: a tag ("pl-PL") or a
// whole Accept-Language list. An empty preference changes nothing.
func WithReaderLanguage(ctx context.Context, preference string) context.Context {
	if preference == "" {
		return ctx
	}
	return context.WithValue(ctx, readerLanguageKey{}, preference)
}

// ReaderLanguage is the preference WithReaderLanguage recorded, or "".
func ReaderLanguage(ctx context.Context) string {
	preference, _ := ctx.Value(readerLanguageKey{}).(string)
	return preference
}

type clientFinishTimeKey struct{}

// WithClientFinishTime marks a detail page that already shows when playback ends.
func WithClientFinishTime(ctx context.Context) context.Context {
	return context.WithValue(ctx, clientFinishTimeKey{}, true)
}

func ClientShowsFinishTime(ctx context.Context) bool {
	return ctx.Value(clientFinishTimeKey{}) == true
}
