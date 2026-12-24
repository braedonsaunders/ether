package keep

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"maps"
	"strconv"

	"github.com/braedonsaunders/ether/internal/admins"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

var ErrForbidden = errors.New("keep: permission denied")

// Principal comes from console authentication. The zero role grants nothing.
type Principal struct {
	ID    int64
	Owner bool
	Role  admins.Role
}

func (p Principal) allows(permission string) bool {
	return p.Owner || p.ID > 0 && p.Role.Has(permission)
}

func (p Principal) reason() Reason {
	return Reason{Reason: "owner", Source: strconv.FormatInt(p.ID, 10)}
}

// ProfileFor resolves the effective library profile for a principal and title.
// An empty result requests fallback to the home profile (user ID zero).
type ProfileFor func(context.Context, int64, core.RatingKey) (string, error)

type Service struct {
	Store *Store
	// Enabled is the owner's switch for Keep as a whole; nil is off.
	Enabled    func() bool
	ProfileFor ProfileFor
	// Configured is the current credential fingerprint of each enabled
	// debrid provider, read for each page (Evidence.Configured).
	Configured func() map[string]string
	// Titles names catalogued titles from the local mirror; optional.
	Titles func(context.Context, []core.RatingKey) ([]core.Title, error)
	// Tracks reads the stored probes of files (Media); optional.
	Tracks func(context.Context, []vault.TrackTarget) (map[vault.TrackTarget]core.MediaInfo, error)
	// CatalogTitle, Review and HeldOn serve a candidate review (candidates.go):
	// the catalogued title, Keep's own search with what it ruled out, and one
	// reading of the accounts: which have each listed info hash, and whether one
	// missing from on is proven to be on no account (debrid.Service.KeepHeldOn).
	// Without CatalogTitle or Review a review fails.
	CatalogTitle func(context.Context, core.RatingKey) (*core.Title, error)
	// StoredTitle is the title as the catalogue has it stored, also one it does
	// not show: which episode a key is. Without it that is not known.
	StoredTitle func(context.Context, core.RatingKey) (*core.Title, error)
	Review      func(context.Context, *core.Title, string) (core.KeepReview, error)
	HeldOn      func(context.Context) (on map[string][]Place, proven bool)
	// Compare has the leader compare the show of a kept title with the
	// catalogue at once, and does not wait for it. Nil: when it next does.
	Compare func(core.RatingKey)
	// Season and ReviewSeason serve a season search (seasons.go) besides those:
	// the season an episode can be searched by, and one search ranked for each
	// kept episode. EpisodeNumbers has the number of each stored episode in the
	// order the show is set to, without a request, which its key need not say;
	// without it the keys count. PackEpisodes reads a stored file list: rows are one torrent
	// as it was ranked for each of titles; optional. Without Season or
	// ReviewSeason a season search fails.
	Season         func(*core.Title) (int, bool)
	ReviewSeason   func(context.Context, []core.KeepSeasonEpisode) ([]core.KeepSeasonReview, error)
	EpisodeNumbers func(ctx context.Context, show core.RatingKey) (map[core.RatingKey]core.EpisodeNumber, error)
	PackEpisodes   func(ctx context.Context, rows []core.Release, titles []*core.Title) (has []bool, known bool, err error)
	// Work admits a review to the server's lifetime work: shutdown cancels
	// it and waits for it, and admits none after it begins. Nil runs a
	// review detached (tests).
	Work func(context.Context) (context.Context, func(), bool)
	// Episodes is what the catalogue has stored of a show's episodes, for a
	// preview. It asks no provider.
	Episodes func(context.Context, core.RatingKey) (core.EpisodeList, error)
}

// On reports whether Keep is switched on. The API asks before every change.
func (s Service) On() bool { return s.Enabled != nil && s.Enabled() }

// Keep records the wish and, for a film or episode, its first job atomically.
// A show is kept with the default policy (KeepShow).
func (s Service) Keep(ctx context.Context, p Principal, key core.RatingKey) (Keep, error) {
	if !p.allows("sources.manage") {
		return Keep{}, ErrForbidden
	}
	k := Keep{TitleKey: key, Scope: ScopeTitle, Slot: AutoSlot}
	switch key.Kind() {
	case core.KindShow:
		return s.KeepShow(ctx, p, key, nil)
	case core.KindMovie, core.KindEpisode:
	default:
		return Keep{}, errors.New("keep: expected a film, episode or show")
	}
	// An episode that is not known now gets its id at the next comparison.
	at, _, err := s.episodeAt(ctx, key)
	if err != nil {
		return Keep{}, err
	}
	k.story = at.Story
	existing, err := s.Store.addExisting(ctx, k, p.reason())
	if !errors.Is(err, ErrNotFound) {
		if err != nil {
			existing = Keep{}
		}
		return existing, s.refused(key, err)
	}
	if former, err := s.keptBefore(ctx, key, at); err != nil {
		return Keep{}, err
	} else if former != 0 {
		return Keep{}, s.refused(former, ErrRenumbered)
	}
	// Resolve outside the write transaction. If another first press wins
	// meanwhile, the upsert below preserves its settings.
	if k.Profile, err = s.profile(ctx, p, key); err != nil {
		return Keep{}, err
	}
	k, err = s.Store.add(ctx, k, p.reason(), rand.Text())
	return k, s.refused(key, err)
}

// profile is the library profile the title is kept with for p, else the home
// profile.
func (s Service) profile(ctx context.Context, p Principal, key core.RatingKey) (string, error) {
	profile, err := s.ProfileFor(ctx, p.ID, key)
	if err == nil && profile == "" && p.ID != 0 {
		profile, err = s.ProfileFor(ctx, 0, key)
	}
	if err == nil && profile == "" {
		err = errors.New("keep: missing home profile")
	}
	return profile, err
}

// keptBefore is the key of its show the episode is still kept under although
// it is not there any more; 0 if there is none. That title is on its way to
// here.
func (s Service) keptBefore(ctx context.Context, key core.RatingKey, now CatalogueStory) (core.RatingKey, error) {
	keys, err := s.Store.keptFor(ctx, now.Story, key)
	if err != nil {
		return 0, err
	}
	for _, k := range keys {
		at, linked, err := s.episodeAt(ctx, k)
		if err != nil {
			return 0, err
		}
		if same, _ := at.Same(now.Story); !same && !linked && at.Show == now.Show {
			return k, nil
		}
	}
	return 0, nil
}

// Unkeep returns true only when the last reason was removed.
func (s Service) Unkeep(ctx context.Context, p Principal, id int64) (bool, error) {
	if !p.allows("sources.manage") {
		return false, ErrForbidden
	}
	return s.Store.RemoveReason(ctx, id, p.reason())
}

// ConfirmLoss ends the freeze of the account a configured provider uses and
// accepts the missing copies as they were shown (frozenSet): they are gone.
// When the set has changed since, or the provider no longer uses a frozen
// account, it changes nothing and returns ErrStale.
func (s Service) ConfirmLoss(ctx context.Context, p Principal, provider, set string) error {
	configured := map[string]string{}
	if s.Configured != nil {
		// Asked before the transaction holds a lock of the database.
		maps.Copy(configured, s.Configured())
	}
	return s.confirmLoss(ctx, p, set, func(st *Store) (freeze, error) {
		frozen, err := st.freezes(ctx, configured)
		for _, f := range frozen {
			if f.provider == provider {
				return f, err
			}
		}
		return freeze{}, cmp.Or(err, ErrStale)
	})
}

// confirmLoss confirms the set of the freeze that frozen finds inside the
// transaction.
func (s Service) confirmLoss(ctx context.Context, p Principal, set string, frozen func(*Store) (freeze, error)) error {
	if !p.Owner {
		return ErrForbidden
	}
	return s.Store.tx(ctx, func(tx *sql.Tx) error {
		st := s.Store.WithTx(tx)
		if err := st.lockReadings(ctx); err != nil {
			return err
		}
		f, err := frozen(st)
		if err != nil {
			return err
		}
		// No reading can add a miss now. A copy seen meanwhile only leaves
		// the set, and the update below then leaves it alone.
		shown, err := st.frozenSet(ctx, f)
		if err != nil {
			return err
		}
		if shown != set {
			return ErrStale
		}
		fp := f.account
		if err := changed(tx.ExecContext(ctx, `DELETE FROM keep_account_freezes WHERE account_fp=? AND frozen_at=?`, fp, f.at)); err != nil {
			return err
		}
		st.tellList()
		now, err := st.DatabaseTime(ctx)
		if err != nil {
			return err
		}
		released := HistoryEvent{Event: EventAccountReleased, Result: "confirmed", Actor: p.ID}
		holds := map[int64]string{}
		if err := st.each(ctx, `SELECT hold_id,provider_id FROM keep_routes WHERE `+missingRoutes, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id, &released.Account)
			holds[id] = released.Account
			return err
		}, fp); err != nil {
			return err
		}
		if err := st.noteCopies(ctx, holds); err != nil {
			return err
		}
		if err := st.lockRoutes(ctx, missingRoutes, fp); err != nil {
			return err
		}
		failures, err := st.applied(ctx, "keep", failedCopyStep)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE keep_routes SET `+markGone(failures)+`,updated_at=? WHERE `+missingRoutes, ms(now), ms(now), fp); err != nil {
			return err
		}
		if err := st.record(ctx, now, released); err != nil {
			return err
		}
		return s.Store.evidence(ctx, tx, "")
	})
}
