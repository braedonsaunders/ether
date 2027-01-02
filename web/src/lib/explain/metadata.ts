import { msg } from "../../i18n";
import type { Explain } from "./index";

/**
 * Metadata pages (Ratings; Artwork, Episode order and Manual titles have no
 * settings rows). Stage B: label, summary and tier only. Ratings settings are
 * stored by their own endpoint, not in the config, so no `config` here.
 */
export const entries: Record<string, Explain> = {
  "ratings-provider": {
    label: msg("Provider"),
    summary: msg("Where IMDb and Rotten Tomatoes scores come from: OMDb or MDBList."),
    tier: "essential",
    aliases: ["omdb", "mdblist", "imdb", "rotten tomatoes", "scores"],
    what: msg(
      "Ether asks this service for IMDb and Rotten Tomatoes scores and keeps them for the badges on posters and for the ratings Plex apps show. The same answer also carries the title's US content rating (such as TV-G), which Ether uses for titles TMDB leaves unrated. Only OMDb and MDBList are supported.",
    ),
    impact: msg(
      "One web request per title when its score is missing or older than the cache time, sent to the provider with your key. OMDb refuses requests once its daily limit is spent and MDBList does the same when its quota is spent: Ether then pauses lookups until you save these settings or the provider answers again. Changing the provider does not delete the scores already cached.",
    ),
    bestFor: msg(
      "OMDb when you only want IMDb and Rotten Tomatoes critics scores. MDBList when you also want the Rotten Tomatoes audience score.",
    ),
    avoidWhen: msg("Without a key for the chosen provider: no scores are looked up."),
    suggestion: msg(
      "Pick the provider you already have a key for. Choose MDBList if you want the Rotten Tomatoes audience score as a Plex rating.",
    ),
    default: msg("OMDb."),
    related: ["ratings-api-key", "ratings-backup-provider", "ratings-keep-scores-for"],
  },
  "ratings-api-key": {
    label: msg("API key"),
    summary: msg("Your key for the chosen ratings provider."),
    tier: "essential",
    aliases: ["omdb key", "mdblist key", "token", "imdb key"],
    what: msg(
      "The key Ether sends to the chosen provider with every score lookup. It is stored encrypted and the page only ever shows a placeholder once it is saved. Ratings cannot be turned on without a key.",
    ),
    impact: msg(
      "Lookups use your own quota at the provider, not Ether's. If the provider rejects the key, lookups pause for one hour and then resume by themselves, so they are tried and refused again until the key is fixed. Saving settings ends the pause early.",
    ),
    avoidWhen: msg(
      "Do not paste the key for the other provider: each provider keeps its own key, and switching the provider switches the key field.",
    ),
    default: msg("Empty."),
    related: ["ratings-provider"],
  },
  "ratings-backup-provider": {
    label: msg("Backup ratings provider"),
    summary: msg("A second provider Ether asks when the first has no score."),
    tier: "more",
    aliases: ["fallback ratings", "second provider", "omdb", "mdblist"],
    what: msg(
      "A second provider Ether asks only when the first provider's answer lacks a score you chose for the main or second Plex rating. Scores the first provider returned are kept; the backup fills in the missing sources only. It must differ from the main provider and needs its own key.",
    ),
    impact: msg(
      "Up to one extra request per title, only when the first provider has no score for a chosen source. This spends quota at both providers. Scores are cached per provider pair.",
    ),
    bestFor: msg(
      "Choosing a score one provider cannot supply, such as Rotten Tomatoes audience (MDBList only) alongside IMDb.",
    ),
    avoidWhen: msg(
      "When the main provider already supplies both scores you chose: the backup is never asked.",
    ),
    suggestion: msg("Leave off unless the main provider leaves gaps in the scores you picked."),
    default: msg("None."),
    related: [
      "ratings-provider",
      "ratings-backup-api-key",
      "ratings-plex-rating",
      "ratings-plex-audience-rating",
    ],
  },
  "ratings-backup-api-key": {
    label: msg("Backup API key"),
    summary: msg("Your key for the backup ratings provider."),
    tier: "more",
    aliases: ["fallback key", "second api key", "token"],
    what: msg(
      "The key Ether sends to the backup provider. It is stored encrypted. Saving a backup provider without a key is refused.",
    ),
    impact: msg("Lookups use your own quota at the backup provider."),
    default: msg("Empty."),
    related: ["ratings-backup-provider"],
  },
  "ratings-plex-rating": {
    label: msg("Plex rating"),
    summary: msg("Which score shows as the main rating on a title's page."),
    tier: "more",
    aliases: ["imdb", "rotten tomatoes", "critic score", "poster rating", "badge"],
    what: msg(
      "Chooses which score fills the main rating slot that Plex apps show on a title's page: IMDb, Rotten Tomatoes critics or Rotten Tomatoes audience (MDBList). If the title has no cached score from that source, the setting for a missing rating decides what is shown. Keeping the catalogue default leaves the slot as it is.",
    ),
    impact: msg(
      "No extra requests by itself: it picks among scores already looked up. Takes effect for each title as its page is next built.",
    ),
    bestFor: msg("Showing the score your viewers trust most as the first rating."),
    suggestion: msg("Rotten Tomatoes critics is the default and works with either provider."),
    default: msg("Rotten Tomatoes critics."),
    related: ["ratings-plex-audience-rating", "ratings-when-missing", "ratings-provider"],
  },
  "ratings-plex-audience-rating": {
    label: msg("Plex audience rating"),
    summary: msg("Which score shows as the second rating beside the main one."),
    tier: "more",
    aliases: ["popcorn", "audience score", "imdb", "second rating"],
    what: msg(
      "Chooses which score fills the second rating slot beside the main one. It has the same choices as the main rating plus None, which leaves the second slot empty.",
    ),
    impact: msg("No extra requests by itself: it picks among scores already looked up."),
    bestFor: msg(
      "None when you want a single rating shown, or IMDb beside Rotten Tomatoes critics.",
    ),
    suggestion: msg("IMDb: it is the default and both providers supply it."),
    default: msg("IMDb."),
    related: ["ratings-plex-rating", "ratings-when-missing", "ratings-backup-provider"],
  },
  "ratings-when-missing": {
    label: msg("When a rating is missing"),
    summary: msg("Whether a title with no provider score shows the catalogue rating or none."),
    tier: "more",
    aliases: ["no score", "blank rating", "fallback rating", "unrated"],
    what: msg(
      "Decides what a rating slot shows for a title that has no score from the source you chose. Using the catalogue rating shows the TMDB score (rounded to one decimal) when TMDB has votes for the title. Showing no rating leaves the slot empty, so a TMDB score is never passed off as IMDb or Rotten Tomatoes.",
    ),
    impact: msg(
      "No requests and no cost. Affects only titles the provider has no score for, mostly new, obscure or unreleased ones.",
    ),
    bestFor: msg(
      "Show no rating when you want every visible score to come from the provider you chose.",
    ),
    suggestion: msg(
      "Use catalogue rating, so new titles still show a score; the TMDB score is labelled as TMDB.",
    ),
    default: msg("Use catalogue rating."),
    related: ["ratings-plex-rating", "ratings-plex-audience-rating"],
  },
  "ratings-keep-scores-for": {
    label: msg("Keep scores for"),
    summary: msg("Hours before a title's scores are looked up again."),
    tier: "more",
    aliases: ["ratings cache", "score refresh", "stale ratings", "cache time"],
    what: msg(
      "How many hours a title's scores are trusted before Ether asks the provider again. It accepts 1 to 2160 hours (90 days). A title is looked up again the next time it is needed once its scores are older than this, and a background pass refreshes titles missing a recent answer.",
    ),
    impact: msg(
      "A shorter time keeps scores current but spends more of your provider quota and makes more outgoing requests. A longer time uses less quota and shows older scores.",
    ),
    bestFor: msg(
      "Longer times for a large library or a free provider plan. Shorter times only when you watch scores change, such as for new releases.",
    ),
    suggestion: msg("Keep 168 hours (7 days); raise it if your provider's quota runs out."),
    default: msg("168 hours (7 days)."),
    related: ["ratings-provider"],
  },
};
