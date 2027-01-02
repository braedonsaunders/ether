package core

import "context"

type fetchTitleKey struct{}

type fetchTitle struct {
	title, show   RatingKey
	sources       *SourcePolicy
	anime, scoped bool
}

// WithFetchTitle names the title (and, for an episode, its show) that NZB
// downloads made under ctx are for, so the download record can name them.
func WithFetchTitle(ctx context.Context, t *Title) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, fetchTitleKey{}, fetchTitle{title: t.Key, show: t.EpisodeShowKey()})
}

// FetchTitle returns the title and show keys from WithFetchTitle, or zero.
func FetchTitle(ctx context.Context) (title, show RatingKey) {
	f, _ := ctx.Value(fetchTitleKey{}).(fetchTitle)
	return f.title, f.show
}

// WithFetchSources carries the same permission as the title search if a
// stored file turns out to need another download.
func WithFetchSources(ctx context.Context, t *Title, sources *SourcePolicy) context.Context {
	if t == nil {
		return ctx
	}
	return context.WithValue(ctx, fetchTitleKey{}, fetchTitle{title: t.Key, show: t.EpisodeShowKey(), sources: sources, anime: t.IsAnime(), scoped: true})
}

// FetchSources distinguishes an unrestricted profile from an unknown one.
func FetchSources(ctx context.Context) (sources *SourcePolicy, anime, scoped bool) {
	f, _ := ctx.Value(fetchTitleKey{}).(fetchTitle)
	return f.sources, f.anime, f.scoped
}
