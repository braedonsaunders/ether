package experience

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestLocalEpisodesReadsAShowOncePerRequest(t *testing.T) {
	viewer := &core.User{ID: 1}
	calls := 0
	first := core.Title{Key: core.EpisodeKey(9, 1, 1), Type: core.TypeEpisode, Season: 1}
	second := core.Title{Key: core.EpisodeKey(9, 2, 1), Type: core.TypeEpisode, Season: 2}
	s := &Service{d: ServiceDeps{
		Active:     func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Visibility: Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
		AiredEpisodes: func(context.Context, core.RatingKey, int, int) (core.Page, error) {
			calls++
			return core.Page{Items: []core.Title{first, second}, Total: 2}, nil
		},
	}}
	ctx := frontend.WithRequestMemo(context.Background())
	seasonOne, complete, err := s.LocalEpisodes(ctx, viewer, core.SeasonKey(9, 1))
	seasonTwo, completeTwo, errTwo := s.LocalEpisodes(ctx, viewer, core.SeasonKey(9, 2))
	if err != nil || errTwo != nil || !complete || !completeTwo || calls != 1 {
		t.Fatalf("calls=%d complete=%v %v err=%v %v", calls, complete, completeTwo, err, errTwo)
	}
	if len(seasonOne) != 1 || seasonOne[0].Season != 1 || len(seasonTwo) != 1 || seasonTwo[0].Season != 2 {
		t.Fatalf("seasons %#v %#v", seasonOne, seasonTwo)
	}
}

// evidencePolicy notes each title it has to judge without the stored facts
// that were read for a batch.
type evidencePolicy struct {
	batches int
	alone   []core.RatingKey
}

type evidencePolicyKey struct{}

func (p *evidencePolicy) PrepareVisibilityEvidence(ctx context.Context, _ *core.User, titles []core.Title) context.Context {
	p.batches++
	known := map[core.RatingKey]bool{}
	for _, title := range titles {
		known[title.Key] = true
	}
	return context.WithValue(ctx, evidencePolicyKey{}, known)
}

func (p *evidencePolicy) Allowed(_ *core.User, title *core.Title) bool {
	p.alone = append(p.alone, title.Key)
	return title.Season != 2
}

func (p *evidencePolicy) AllowedInContext(ctx context.Context, u *core.User, title *core.Title) bool {
	if known, _ := ctx.Value(evidencePolicyKey{}).(map[core.RatingKey]bool); !known[title.Key] {
		return p.Allowed(u, title)
	}
	return title.Season != 2
}

// The badges of twenty long series count thousands of episodes. A viewer whose
// share names a label had the database asked for every one of them and its
// series.
func TestLocalEpisodesReadAPagesPolicyOnce(t *testing.T) {
	viewer := &core.User{ID: 1}
	policy := &evidencePolicy{}
	var shows []core.RatingKey
	parents := map[core.RatingKey]core.Title{}
	pages := map[core.RatingKey]core.Page{}
	for n := range int64(3) {
		show := core.ShowKey(9 + n)
		shows = append(shows, show)
		parents[show] = core.Title{Key: show, Type: core.TypeShow}
		var items []core.Title
		for season := range 2 {
			for episode := range 5 {
				items = append(items, core.Title{Key: core.EpisodeKey(9+n, season+1, episode+1), ShowKey: show, Type: core.TypeEpisode, Season: season + 1})
			}
		}
		pages[show] = core.Page{Items: items, Total: len(items)}
	}
	s := &Service{d: ServiceDeps{
		Active:     func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Visibility: Visibility{Policy: policy, SectionFor: func(core.MediaType) (int, bool) { return 1, true }},
		CachedGetMany: func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return parents, nil
		},
		AiredEpisodes: func(_ context.Context, show core.RatingKey, _, _ int) (core.Page, error) { return pages[show], nil },
	}}
	lists, err := s.localEpisodesMany(t.Context(), viewer, shows)
	if err != nil {
		t.Fatal(err)
	}
	for _, show := range shows {
		if n := len(lists[show].Items); n != 5 {
			t.Errorf("%d episodes of %d, want the five of the first season", n, show)
		}
	}
	if len(policy.alone) != 0 || policy.batches > 2 {
		t.Errorf("judged %d titles one by one, in %d batches", len(policy.alone), policy.batches)
	}
}
