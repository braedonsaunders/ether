import { msg, t } from "../../i18n";
import type { Explain } from "./index";

/** Releases pages. Sources: orchestration/artifacts/console-redesign/build/sources-stage1.md */
export const entries: Record<string, Explain> = {
  // ---- Releases > Searching --------------------------------------------------
  "start-before-the-health-check-finishes": {
    label: msg("Start before the health check finishes"),
    tier: "more",
    aliases: ["slow start", "faster play", "start playing early", "waiting to play"],
    config: "resolver.optimisticStart",
    summary: msg(
      "Starts playing the best Usenet release straight away and checks it in the background.",
    ),
    what: msg(
      "Ether starts the top Usenet release without waiting for its health check. If the check fails in the background, Ether marks that release bad and moves to another one.",
    ),
    impact: msg(
      "Playback starts sooner. The cost is an occasional mid-start switch to another release when the first one turns out to be incomplete. Applies to Usenet releases only.",
    ),
    bestFor: msg("When quick starts matter more than never seeing a switch."),
    avoidWhen: msg("Your Usenet releases are often broken, so you would see many switches."),
    suggestion: msg("Turn on if starts feel slow and your releases are mostly healthy."),
    default: msg("Off: Ether finishes the check before it starts playing."),
    related: ["concurrent-checks", "healthSamples"],
  },
  "concurrent-checks": {
    label: msg("Concurrent checks"),
    tier: "more",
    aliases: ["parallel checks", "health check speed", "simultaneous"],
    config: "resolver.healthRace",
    summary: msg(
      "How many releases Ether health-checks at the same moment when choosing what to play.",
    ),
    what: msg(
      "Ranked selection checks mostly in order of preference. First healthy of 2, 3 or 4 checks that many releases at once and plays whichever passes first.",
    ),
    impact: msg(
      "Each check downloads a small file from your indexers, so more checks means more indexer use and a few extra downloads. In return a broken top release costs less waiting.",
    ),
    bestFor: msg("The best release is often broken or slow, and you wait for the next one."),
    avoidWhen: msg("Your indexers have tight request or download limits."),
    suggestion: msg(
      "Keep Ranked selection unless broken top releases are common; then try First healthy of 2.",
    ),
    default: msg("Ranked selection."),
    related: ["start-before-the-health-check-finishes", "maxCandidates"],
  },
  maxCandidates: {
    label: msg("Releases to keep ready"),
    tier: "more",
    aliases: ["candidates", "how many releases", "ready copies", "backup releases"],
    config: "resolver.maxCandidates",
    summary: msg("How many backup releases Ether lines up behind the one it plays."),
    what: msg(
      "If the release being played fails, Ether can switch to one of these backups quickly instead of searching again.",
    ),
    impact: msg("Affects failover during playback only."),
    bestFor: msg("A failed release too often leaves nothing to switch to."),
    default: msg("3. A blank or zero value also means 3."),
    related: ["concurrent-checks"],
  },
  healthSamples: {
    label: msg("Health check samples"),
    tier: "expert",
    aliases: ["backup releases", "fallback copies", "retry count", "spare releases"],
    config: "resolver.healthSamples",
    summary: msg(
      "How many pieces of a Usenet release Ether spot-checks on your news server before trusting it.",
    ),
    what: msg(
      "This is the smallest number of pieces checked. Large releases get more, so the number scales up with size.",
    ),
    impact: msg(
      "A higher number catches more incomplete releases but means more checking and a slower check.",
    ),
    bestFor: msg("Releases pass the check but then stall during playback."),
    suggestion: msg("Raise it in steps if releases pass and then stall; leave at 12 otherwise."),
    default: msg("12."),
    related: ["start-before-the-health-check-finishes"],
  },
  searchCacheTtl: {
    label: msg("Remember searches for"),
    tier: "more",
    aliases: ["indexer cache", "search cache", "repeat searches", "cache time"],
    config: "resolver.searchCacheTtl",
    summary: msg("How long Ether keeps an indexer's search results before it asks again."),
    what: msg(
      "Ether reuses a search result until this time passes. A search that found nothing is forgotten sooner (after about 3 minutes).",
    ),
    impact: msg(
      "Shorter means fresher releases but more requests to your indexers. Longer means fewer requests but slower to see new releases.",
    ),
    bestFor: msg(
      "Shorten it if new releases are slow to show up; lengthen it to ask your indexers less often.",
    ),
    default: msg("6 hours. A blank or zero value also means 6 hours."),
  },
  unavailableCooloff: {
    label: msg("Retry unavailable titles after"),
    tier: "more",
    aliases: ["not found", "retry later", "missing titles", "cooldown", "no results"],
    config: "resolver.unavailableCooloff",
    summary: msg(
      "How long Ether waits before searching again for a title that has no playable release.",
    ),
    what: msg(
      "When a title has no playable release, Ether marks it unavailable and does not search again until this much time has passed. Titles released in the last three days never wait longer than three minutes.",
    ),
    impact: msg(
      "Shorter means a title can play sooner once a release appears, at the cost of more searches.",
    ),
    bestFor: msg("Titles you are waiting for stay unavailable too long: shorten it."),
    default: msg("24 hours. A blank or zero value also means 24 hours."),
    related: ["searchCacheTtl"],
  },

  // ---- Releases > Profiles > Version menu (schema fields) ---------------------
  oneVersionPerResolution: {
    label: msg("One version per resolution"),
    summary: msg(
      "Show Auto and one copy at each available resolution. This takes the place of extra copies in the version menu.",
    ),
    what: msg(
      "Auto stays first, followed by one copy each at 4K, 1080p, 720p and standard definition when available. This replaces extra copies and choices by audio language until you turn it off.",
    ),
    default: msg("Off"),
    tier: "essential",
    config: "resolver.oneVersionPerResolution",
    aliases: ["one copy", "picture quality", "4k 1080p 720p sd", "versions menu", "version picker"],
    related: ["offerHigherVersions"],
  },
  sameQualityAlternatives: {
    label: msg("Same-quality versions to offer"),
    config: "resolver.sameQualityAlternatives",
    summary: msg("Listed after Auto in the app's version menu."),
    tier: "more",
    aliases: ["versions menu", "other copies", "duplicate versions", "version picker"],
    what: msg(
      "After Auto, the version menu lists this many other releases of the same cut, resolution and HDR type, named by quality, audio, size and release group. If the release Auto picked fails, a viewer can switch to one of them. 0 turns the extra versions off.",
    ),
    impact: msg(
      "Each extra version is another release Ether has to rank for the menu. Viewers see a longer version list in Plex, Jellyfin, Emby, Vela and Silo.",
    ),
    bestFor: msg("A release sometimes fails and viewers want to switch by hand."),
    avoidWhen: msg("You want a short menu with only Auto."),
    suggestion: msg("Leave at 1. The most you can offer is 5."),
    default: msg("1."),
    related: [
      "oneVersionPerResolution",
      "alternativesPerResolution",
      "offerHigherVersions",
      "languageVersions",
    ],
  },
  alternativesPerResolution: {
    label: msg("Offer alternatives at every resolution"),
    summary: msg(
      "Apply the alternatives count to each available resolution, up to seven versions total.",
    ),
    tier: "more",
    aliases: ["versions menu", "1080p 720p", "other qualities", "resolution choices"],
    config: "resolver.alternativesPerResolution",
    what: msg(
      "Instead of listing the extra versions as same-quality copies of one release, Ether spreads the count across the available resolutions (4K, 1080p, 720p), within your profile's limit. With one alternative the menu can list a 4K, a 1080p and a 720p release, then one more of each. Every resolution gets a place before extra copies are added, and duplicate files are removed.",
    ),
    impact: msg(
      "The menu can grow to seven entries including Auto. Viewers see more choices; Ether ranks more releases to build them.",
    ),
    bestFor: msg(
      "Viewers want to pick a lower resolution by hand, for example on a weak connection.",
    ),
    avoidWhen: msg("You want the menu to hold only the closest alternatives to Auto."),
    default: msg("Off."),
    related: ["oneVersionPerResolution", "sameQualityAlternatives", "offerHigherVersions"],
  },
  languageVersions: {
    label: msg("Offer a version in each audio language"),
    summary: msg(
      "After Auto, the version menu adds the best copy in each of the viewer's other audio languages.",
    ),
    tier: "more",
    aliases: ["dub", "dual audio", "audio language", "wrong language", "multi language"],
    config: "resolver.languageVersions",
    what: msg(
      "Right after Auto, the version menu adds the best release Ether can find in each of the viewer's other audio languages, ranked by the same profile rules. It never repeats a copy the menu already lists, and a language with no copy is left out. Auto does not change.",
    ),
    impact: msg(
      "At most 3 extra entries per viewer, taken from the viewer's audio languages (or the profile's preferred languages). A profile that requires one language offers only that one.",
    ),
    bestFor: msg(
      "Households that watch in more than one language and want to pick a dub or the original by hand.",
    ),
    avoidWhen: msg("Everyone watches in one language."),
    default: msg("Off."),
    related: ["sameQualityAlternatives"],
  },
  offerHigherVersions: {
    label: msg("Offer higher versions"),
    config: "resolver.offerHigherVersions",
    summary: msg("Offer resolutions above the profile limit."),
    tier: "more",
    aliases: ["4k", "uhd", "2160p", "upgrade quality", "above profile"],
    what: msg(
      "The version menu may list releases taller than the profile's ceiling, for example a 4K copy on a 1080p profile, as extra choices. Auto still follows the profile. Off, the menu keeps to the profile's height, HDR and size limits.",
    ),
    impact: msg(
      "Viewers can pick a copy the profile would normally exclude, and it may be large or need transcoding on their device. It also adds more entries to the menu.",
    ),
    bestFor: msg(
      "A viewer sometimes wants a higher-resolution copy than the profile normally allows.",
    ),
    avoidWhen: msg("Profile limits protect a slow connection or a weak device."),
    default: msg("Off."),
    related: ["sameQualityAlternatives", "alternativesPerResolution"],
  },
  // ---- Releases > Profiles / Pinned / Who gets what (rows on pages shared with other areas) ----
  "source-order": {
    label: msg("Source order"),
    summary: msg("Which source Ether tries first when several can play the same release."),
    tier: "essential",
    aliases: [
      "usenet first",
      "torrent first",
      "debrid priority",
      "prefer usenet",
      "iptv first",
      "prefer iptv",
      "source priority",
    ],
    get what() {
      return [
        t(
          "Ether never trades quality for speed: this only orders releases of equal quality. Start fastest puts the source with the lower measured start time first (until both have enough plays, popular titles use cached debrid first). Usenet first or Debrid first puts that source first on a tie. Always Usenet or Always cached debrid puts that source first even when the other has a better release.",
        ),
        t("IPTV first tries IPTV movies and episodes first when the quality is the same."),
      ].join(" ");
    },
    impact: msg(
      "Always Usenet uses only Usenet releases and local files, so pins and saved version choices on other sources are skipped. Always cached debrid tries every known-cached debrid release first, even over a better-fitting one. The best release from the other source is checked at the same time, and both stay available for failover.",
    ),
    bestFor: msg(
      "You trust one source more than the other, or one is limited by cost or bandwidth.",
    ),
    avoidWhen: msg(
      "You use Always Usenet while relying on pins or plugins that supply other sources.",
    ),
    suggestion: msg("Leave on Start fastest unless you have a reason to force one source."),
    default: msg("Start fastest."),
  },
  "check-quality": {
    label: msg("Who gets what"),
    summary: msg("Check which release a given viewer, device and title would get."),
    tier: "essential",
    aliases: ["test profile", "what will play", "dry run", "simulate", "quality check"],
  },
  "check-preferred-pins": {
    label: msg("Check preferred pins"),
    summary: msg(
      "Once a day, shows on the Pinned page whether each preferred pin's torrent is still on the debrid account.",
    ),
    tier: "more",
    aliases: ["pinned release", "pins", "favourite release", "preferred copy"],
    config: "availability.pinUpkeep",
    what: msg(
      "Once a day, while nothing is playing, Ether reads the torrent lists of your debrid accounts and shows on the Pinned page whether each preferred pin's torrent is Ready, Missing or Unknown. A check stops if playback starts or settings change.",
    ),
    impact: msg(
      "One read of your account torrent lists a day. It adds no torrents, changes no pins and changes no playback. Missing needs every enabled debrid account to be read in full, which only Real-Debrid accounts can be today, so with another provider a pin shows Ready or Unknown.",
    ),
    bestFor: msg(
      "You pin torrents and want to know when a pinned one has dropped off your debrid account.",
    ),
    avoidWhen: msg("You have no preferred torrent pins, or no debrid account."),
    default: msg("Off."),
  },
  // ---- Releases > Blocklist (schema fields) -----------------------------------
  hardSubtitles: {
    label: msg("Burned-in subtitles"),
    summary: msg(
      "Whether releases with burned-in subtitles are preferred against, excluded or allowed.",
    ),
    tier: "more",
    aliases: ["hardsub", "burnt in", "burned in", "baked subs", "open captions"],
    config: "resolver.hardSubtitles",
    what: msg(
      "Ether spots burned-in subtitles from tags in the release name (such as hardsub or hardcoded) and, during playback, from a check of the picture. By default such releases are tried after the others. Exclude never plays them. Allow treats them like any other release.",
    ),
    impact: msg(
      "Exclude can leave a title with no playable release if every copy has burned-in subtitles. Burned-in subtitles cannot be turned off by the viewer.",
    ),
    bestFor: msg(
      "Exclude: viewers who never want subtitles baked into the picture. Allow: titles where only hardsubbed copies exist.",
    ),
    default: msg("Prefer clean: releases with burned-in subtitles are tried last."),
  },
  blockedGroups: {
    label: msg("Blocked release groups"),
    config: "resolver.blockedGroups",
    summary: msg("Release groups whose releases are never played."),
    tier: "more",
    aliases: ["ban group", "blacklist", "bad groups", "scene group"],
    what: msg(
      "Any release whose group matches a name on this list (ignoring upper and lower case) is rejected and never played, whatever its quality.",
    ),
    impact: msg(
      "Nothing to load. If every copy of a title comes from a blocked group, the title has no playable release.",
    ),
    bestFor: msg("A group keeps producing bad or mislabelled releases."),
    avoidWhen: msg(
      "You only want to avoid one release: block that release from the Blocklist page instead.",
    ),
    default: msg("Empty."),
    related: ["blockedTerms"],
  },
  blockedTerms: {
    label: msg("Blocked terms"),
    config: "resolver.blockedTerms",
    summary: msg("Words in a release name that keep it from being played."),
    tier: "more",
    aliases: ["blacklist", "ban words", "cam", "telesync", "bad releases"],
    what: msg(
      "A release is rejected when its name contains one of these words or phrases as whole words (upper and lower case do not matter, and a term can be several words). A rejected release is never played.",
    ),
    impact: msg(
      "Nothing to load. A broad term can hide many releases, and a title may end up with none that play.",
    ),
    bestFor: msg("Keeping out a tag you never want, such as a language or format label."),
    avoidWhen: msg("The word is part of titles you do want."),
    default: msg("Empty."),
    related: ["blockedGroups"],
  },
  // ---- Object fields: one quality profile (drawer) ----------------------------
  "profile-imported-from": {
    label: msg("Imported from"),
    summary: msg("The guide or database this profile was imported from."),
    what: msg(
      "This profile came from a guide or database (TRaSH Guides or Profilarr). While it stays linked, the scheduled sync updates it in place from that source instead of making a copy.",
    ),
  },
  "profile-3d-mode": {
    label: msg("Choose which versions play automatically"),
    summary: msg("Meta Quest headsets prefer 3D automatically unless turned off here."),
    what: msg(
      "Decides how 3D releases are treated for this profile. Off keeps 3D releases out, Prefer ranks them higher, Require plays only 3D releases. Automatic prefers 3D only on Meta Quest headsets; elsewhere 3D releases are not picked unless chosen by hand.",
    ),
  },
  "profile-resolution": {
    label: msg("Resolution"),
    summary: msg("Lowest preferred and highest allowed resolution."),
    what: msg(
      "Sets the lowest preferred and the highest allowed resolution. Releases above the highest are never picked. Releases below the lowest are tried after the others.",
    ),
  },
  "profile-allowed-qualities": {
    label: msg("Allowed qualities"),
    summary: msg("Prefer these qualities. When none match, Ether uses the best available release."),
    what: msg(
      "Releases that match one of these source and resolution pairs rank ahead of those that do not. When nothing matches, Ether uses the best available release instead of failing.",
    ),
  },
  "profile-audio-language": {
    label: msg("Audio language"),
    summary: msg("Which audio language this profile prefers or requires."),
    what: msg(
      "Chooses which audio language this profile wants. Original accepts each title's own language alongside the viewer's languages, and Any accepts every language. A specific language is either Preferred (ranks that language first, then the viewer's languages, then the original) or Required (plays only releases with that audio, and fails if none exist).",
    ),
  },
  "profile-minimum-score": {
    label: msg("Minimum score"),
    summary: msg("Prefer releases that reach this custom-format score."),
    what: msg(
      "Releases whose custom-format score is below this number are tried after the ones that reach it. They are not removed. Ether's own formats, Prefer rules and plugins do not count toward the score.",
    ),
  },
  "profile-upgrade-score": {
    label: msg("Go on until score"),
    summary: msg(
      "Keep looking for a better score until this one is reached. Empty: only while a better quality is wanted.",
    ),
    what: msg(
      "A release has the sum of the scores that the profile gives its custom formats, under Scoring. Here only the formats you created or imported count, as for the minimum score there. Ether's own formats, Prefer rules and plugins do not.",
    ),
  },
  // ---- Object fields: one rule (drawer) ---------------------------------------
  "rule-position": {
    label: msg("Position"),
    summary: msg("Where this rule sits in the list. The first matching rule wins."),
    what: msg(
      "Rules are checked from the top. The first matching rule that names a profile picks the profile. Every matching rule's limits also apply, and the strictest limit wins.",
    ),
  },
  "rule-libraries": {
    label: msg("Library"),
    summary: msg("Which libraries this rule applies to."),
    what: msg(
      "Limits the rule to plays from the chosen libraries, or to every library except those, when the list is inverted. Left empty, the rule matches any library.",
    ),
  },
  "rule-viewers": {
    label: msg("Who"),
    summary: msg("Which viewers this rule applies to."),
    what: msg(
      "Limits the rule to the chosen viewers, or to everyone except them, when the list is inverted. Left empty, the rule matches any viewer.",
    ),
  },
  "rule-devices": {
    label: msg("Device"),
    summary: msg("Which devices this rule applies to."),
    what: msg(
      "Limits the rule to the chosen device groups (TV, mobile, computer), device types, apps or single devices, or to everything except them. Left empty, the rule matches any device.",
    ),
  },
  "rule-where": {
    label: msg("Where"),
    summary: msg("Whether the rule applies at home, away or both."),
    what: msg("Limits the rule to plays at home, plays away from home, or both."),
    suggestion: msg("Away networks take priority over Home networks."),
    related: ["awayNetworks", "homeNetworks"],
  },
  "rule-what": {
    label: msg("What"),
    summary: msg("Whether the rule applies to movies, episodes or both."),
    what: msg("Limits the rule to movies, to episodes, or to both."),
  },
  "rule-away-from-home": {
    label: msg("Away from home"),
    summary: msg("Same profile as at home, or its own profile and limits."),
    what: msg(
      "Away plays use the same profile and limits as at home, or their own. If no rule names a profile, away viewers get the away profile when one is set, and the home default otherwise.",
    ),
  },
  "rule-profile": {
    label: msg("Profile"),
    summary: msg("Ranks the releases for plays that match this rule."),
    what: msg(
      "Plays that match this rule are ranked by this profile. If an earlier matching rule already names a profile, that one is used instead.",
    ),
  },
  "rule-max-resolution": {
    label: msg("Max resolution"),
    summary: msg("Highest resolution this rule allows."),
    what: msg(
      "Plays that match this rule never get a release above this resolution. If several matching rules set a limit, the strictest applies.",
    ),
  },
  "rule-max-bitrate": {
    label: msg("Max bitrate"),
    summary: msg("Highest bitrate this rule allows."),
    what: msg(
      "Plays that match this rule never get a release above this bitrate. If several matching rules set a limit, the strictest applies.",
    ),
  },
  "rule-audio": {
    label: msg("Audio"),
    summary: msg("Whether this rule asks for stereo audio."),
    what: msg(
      "Stereo limits plays that match the rule to stereo-compatible audio: surround formats are removed from what the device is offered. It does not search for stereo releases. As released leaves the audio unchanged.",
    ),
  },
  // ---- Object fields: importing a profile (TRaSH / Profilarr / file) ----------
  "import-what-it-brings": {
    label: msg("What it brings"),
    summary: msg("What importing this profile adds to Ether."),
    what: msg(
      "Shows what the imported profile will add to Ether: its resolution range, HDR policy, the qualities it allows and, once previewed, the number of custom formats that come with it.",
    ),
  },
  "import-database": {
    label: msg("Database"),
    summary: msg("The Profilarr database to import profiles from."),
    what: msg(
      "Chooses the Profilarr database to read profiles from. Ether downloads it from GitHub, so Profilarr itself is not needed.",
    ),
  },
  "import-github-repository": {
    label: msg("GitHub repository"),
    summary: msg("A Profilarr database, for example a fork of Dictionarry's."),
    what: msg(
      "The address of a Profilarr-format database on GitHub, such as a fork of the Dictionarry database.",
    ),
  },
  "import-branch": {
    label: msg("Branch"),
    summary: msg("The branch of the repository to read."),
    what: msg("The branch of that repository to read profiles from."),
  },
  "import-check-it": {
    label: msg("Check it"),
    summary: msg("Checks that the repository can be read before it is added."),
    what: msg(
      "Reads the repository and branch and reports how many profiles it holds, before the database is added.",
    ),
  },
  "import-for-database": {
    label: msg("For"),
    summary: msg("Either works for both. The guide is written for one."),
    what: msg(
      "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
    ),
  },
  "import-for-guide": {
    label: msg("For"),
    summary: msg("Either works for both. The guide is written for one."),
    what: msg(
      "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
    ),
  },
  "import-for-file": {
    label: msg("For"),
    summary: msg("Either works for both. The guide is written for one."),
    what: msg(
      "Chooses whether the profile is made for Radarr (movies) or Sonarr (shows). Either works for both; the guide is written for one.",
    ),
  },
  "import-profile-json": {
    label: msg("Profile JSON"),
    summary: msg("A profile file to paste or upload."),
    what: msg(
      "A Radarr or Sonarr quality profile file in JSON, pasted or uploaded, from TRaSH Guides or anywhere else. Ether turns it into a profile.",
    ),
  },
  "import-keep-in-sync": {
    label: msg("Keep in sync"),
    summary: msg("Updates this profile when the source changes."),
    what: msg(
      "While on, the guide sync updates this profile and its custom formats in place from the source, and does not make a copy. Turned off, the profile keeps its source details but is no longer updated.",
    ),
  },
};
