package app

import (
	"bytes"
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/match"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/vault"
)

// keepUsenet is how Keep gets a copy from Usenet here. It is nil while that is
// held back (resolver.Service.KeepsUsenet), so nothing is downloaded or
// checked then.
func (a *App) keepUsenet() *match.Usenet {
	if !a.resolver.KeepsUsenet() || a.indexers == nil || a.engine == nil {
		return nil
	}
	return &match.Usenet{
		Set: a.fetcher.ProviderSet, Playing: a.somebodyPlays,
		SameQuality: a.resolver.KeepSameQuality,
		Names:       a.indexers.KeepNames, Stored: a.indexers.StoredNZB, Fetch: a.indexers.FetchForKeep, End: a.indexers.KeepFetchEnd,
		Layout: a.keepLayout, Check: a.keepCheck,
	}
}

// keepCheck asks for every article of m. No provider that answers has to be
// asked for what another on its backbone lacks: this only decides whether the
// release is taken.
func (a *App) keepCheck(ctx context.Context, rec *vault.Record, m vault.Member) (core.CopyResult, error) {
	got, err := a.engine.CheckMember(ctx, rec, stream.MemberCheck{Member: m, Whole: true, Playing: a.somebodyPlays})
	if errors.Is(err, stream.ErrNoSavedLayout) {
		err = errors.Join(core.ErrNotMediaFile, err)
	}
	return core.CopyResult{Verdict: got.Verdict, Asked: got.Asked, Why: got.Why, Providers: got.Providers}, err
}

// somebodyPlays is the one question before each thing Keep asks of Usenet.
func (a *App) somebodyPlays() bool { return a.activeSessionCount() > 0 }

// keepLayout learns which files a stored posting has, the one that would play
// for r first.
func (a *App) keepLayout(ctx context.Context, rec *vault.Record, r core.Release) (*vault.Layout, string, error) {
	pack := r.UsenetEpisodePack() && r.Target != nil && r.Target.Episode > 0
	var target []byte
	if pack {
		var err error
		if target, err = debrid.PackEpisodeNZB(rec.XML, r); err != nil {
			return nil, layoutSays(err, pack), err
		}
		if bytes.Equal(target, rec.XML) {
			target = nil // one playable unit stays whole
		}
	}
	l, err := a.engine.LearnLayout(ctx, wantedRecord(rec, r.Target, !r.Info.FullSeason), target, a.somebodyPlays)
	said := ""
	if err != nil && ctx.Err() == nil {
		// Reading takes the "no" of the providers that answer.
		if said = layoutSays(err, pack); said == keep.NZBIncomplete && !a.fetcher.EveryProviderServes() {
			said = ""
		}
	}
	return l, said, err
}

// layoutSays is what a posting without a layout is to the title it was read
// for, "" when the error says nothing of the posting.
func layoutSays(err error, pack bool) string {
	switch {
	case errors.Is(err, core.ErrArticleMissing), errors.Is(err, stream.ErrIncomplete), errors.Is(err, archive.ErrMissingVolume):
		return keep.NZBIncomplete
	case errors.Is(err, core.ErrWrongContent), errors.Is(err, core.ErrNotAvailable), pack && errors.Is(err, stream.ErrNoPlayableFile):
		return keep.NZBWrongFile
	case stream.IsRejection(err), errors.Is(err, stream.ErrNoSavedLayout), errors.Is(err, core.ErrNotMediaFile):
		return keep.NZBNotMedia
	}
	return ""
}
