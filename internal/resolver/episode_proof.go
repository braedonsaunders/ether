package resolver

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// episodeProof is what shows, beside a name that any show of that name can have, that
// a release is the asked show's. A release without any is refused if it was posted
// before the show began (releasepolicy.EpisodePostedEarly). What only explains a name,
// such as the exact number, a language, a name in an anime database or a year that is
// not the show's, is no proof.
type episodeProof int

const (
	proofNone         episodeProof = iota
	proofOwner                     // the owner matched the file
	proofID                        // its source names the show's ID
	proofAddon                     // an add-on was asked for this episode by the show's ID
	proofAnimeTorrent              // an anime database has this torrent for the episode
	proofMetadata                  // the name, looked up, is the show's
	proofYear                      // the show's year
	proofLongRunning               // a late episode of a show that began long before the year
	proofTitle                     // the episode's title, if not every show has one like it
	proofDate                      // the episode's date
	proofSeason                    // the season's own name
	proofOwnName                   // a name that its namesakes do not have
	proofAnimeStyle                // packed as anime, which its namesakes are not
	proofPin                       // the owner pinned it for the title
	proofKept                      // the title is kept with it
	episodeProofs
)

// evidence is what tells a release of the show from one of its namesakes in the
// catalogue; "" for a proof that does not (proofAfterCheck gives none of those).
func (p episodeProof) evidence() string {
	switch p {
	case proofOwner:
		return "owner-matched vault release"
	case proofLongRunning:
		return "corroborated long-running series episode"
	case proofID, proofYear, proofTitle, proofDate:
		return "corroborated series identity"
	case proofOwnName:
		return "distinctive series title"
	case proofAnimeStyle:
		return AnimeReleaseStyleIdentityReason
	}
	return ""
}

// episodeProof is the first of seen, what the checks of t's release found
// (proofAfterCheck, releaseIdentityCheck, seasonRequest), else whether it is t's own
// copy where those count (rankEnv.ownCopies). raw is the row as its source gave it. A
// title such as "Pilot" is no proof here: the older show can have it too.
func (s *Service) episodeProof(t *core.Title, raw core.Release, own bool, seen ...episodeProof) episodeProof {
	anyShows := releaseparse.GenericEpisodeTitle(t.Title)
	for _, p := range seen {
		if p != proofNone && !(p == proofTitle && anyShows) {
			return p
		}
	}
	if own {
		return s.ownCopy(t, raw)
	}
	return proofNone
}

// ownCopy reports whether rel, a row as its source gave it, is t's own copy. That was
// judged before, and by a person where one picked it. It reads memory only.
func (s *Service) ownCopy(t *core.Title, rel core.Release) episodeProof {
	switch {
	case s.pinnedTo(t, rel):
		return proofPin
	case s.KeptWith(t, rel):
		return proofKept
	}
	return proofNone
}
