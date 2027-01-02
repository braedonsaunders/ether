package core

import "context"

type relayedTextKey struct{}

// WithRelayedText marks a text stream that another server passes on to the app.
// Such a stream must not end as if it were whole when it was cut short.
func WithRelayedText(ctx context.Context) context.Context {
	return context.WithValue(ctx, relayedTextKey{}, true)
}

// RelayedText reports a stream marked by WithRelayedText.
func RelayedText(ctx context.Context) bool {
	return ctx.Value(relayedTextKey{}) == true
}
