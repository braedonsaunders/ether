import { msg } from "../../i18n";
import type { Explain } from "./index";

/** Sources pages (stage B6). Pass 1: label, summary, tier and config only. */
export const entries: Record<string, Explain> = {
  cachedOnly: {
    label: msg("Cached torrents only"),
    summary: msg(
      "Only plays torrents your debrid service already holds, so nothing is downloaded and playback never waits.",
    ),
    tier: "essential",
    aliases: ["debrid", "instant", "real-debrid", "alldebrid", "torbox", "torrin", "no waiting"],
    config: "debrid.cachedOnly",
    what: msg(
      "Ether plays a torrent only when your debrid service can serve it right now. A torrent that is not cached is left on the account to download and that release is skipped for now. Turned off, pressing Play on a title with no cached release sends its best release to your first debrid service that takes it, and the player says it is downloading.",
    ),
    impact: msg(
      "On: playback never waits for a download, but a title with no cached release may show none to play. Off: one download per title starts on your debrid account and uses its active-download limit. Applies at once, without a restart.",
    ),
    bestFor: msg("Anyone who wants Play to either start or fail fast."),
    avoidWhen: msg("You are happy to wait for a download of a rare title."),
    suggestion: msg(
      "Leave on. Turn it off for one title you want, press Play, and turn it back on.",
    ),
    default: msg("On."),
    related: ["removeUncached"],
  },
  mediaDeliveryProviders: {
    label: msg("Media delivery"),
    summary: msg("How one debrid service's files reach the player."),
    tier: "more",
    aliases: ["direct play", "relay", "redirect", "real-debrid", "alldebrid", "premiumize"],
    config: "server.mediaDeliveryProviders",
    what: msg(
      "Relay through Ether sends the files through this server. Auto and Redirect to the source let apps fetch them from the debrid service. Redirect also sends players past an outbound proxy rule for that service.",
    ),
    related: ["mediaDelivery"],
  },
  removeUncached: {
    label: msg("Remove uncached torrents"),
    summary: msg(
      "Removes torrents Ether added that turned out not to be cached; cached ones stay for instant replays.",
    ),
    tier: "more",
    aliases: ["debrid cleanup", "delete torrents", "clean up", "real-debrid"],
    config: "debrid.removeUncached",
    what: msg(
      "Torrents Ether added to your debrid account that turn out not to be cached are removed again. Cached torrents stay on the account, so the next play of that title starts straight away.",
    ),
    impact: msg("Keeps your debrid account list clean; no extra bandwidth."),
    bestFor: msg("Accounts you also use for other things."),
    avoidWhen: msg(
      "You turned off Cached torrents only and want uncached downloads to finish: removal only applies with Cached torrents only on.",
    ),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["cachedOnly"],
  },
  chunkBytes: {
    label: msg("Largest range request"),
    summary: msg(
      "The biggest single request Ether makes to a debrid host, growing from a small first request.",
    ),
    tier: "expert",
    aliases: ["range size", "chunk size", "debrid speed", "buffering"],
    config: "debrid.chunkBytes",
    what: msg(
      "Sets the largest single range request Ether sends to a debrid host. Requests start small so the first byte arrives fast and grow towards this size. Left at 0, the limit is 8 MiB, and read-ahead or a seek's first request to a host with a measured slow start may use that host's adaptive size, up to 64 MiB.",
    ),
    bestFor: msg("Hosts that reject large range requests."),
    avoidWhen: msg("Playback works; the automatic sizing already adapts to each host."),
    suggestion: msg("Leave at 0."),
    default: msg("0, meaning 8 MiB (adaptive up to 64 MiB for slow-starting hosts)."),
    related: ["readAheadChunks", "maxConnections"],
  },
  readAheadChunks: {
    label: msg("Fixed read-ahead"),
    summary: msg(
      "How many chunks Ether reads ahead of playback; 0 adapts to the measured speed and -1 turns it off.",
    ),
    tier: "expert",
    aliases: ["buffering", "prefetch", "buffer", "stutter", "debrid speed"],
    config: "debrid.readAheadChunks",
    what: msg(
      "Fixes how many chunks Ether reads ahead of playback from a debrid host. 0 adapts to the measured speed; a negative number turns read-ahead off.",
    ),
    impact: msg(
      "Higher values use more bandwidth and memory per stream; off means every read waits on the host.",
    ),
    avoidWhen: msg("Playback is smooth: the adaptive value follows measured throughput."),
    suggestion: msg("Leave at 0."),
    default: msg("0 (adapt to measured speed)."),
    related: ["chunkBytes", "maxConnections"],
  },
  maxConnections: {
    label: msg("Connections per file"),
    summary: msg("How many range requests Ether runs at once for one open debrid file."),
    tier: "expert",
    aliases: ["parallel connections", "debrid speed", "buffering", "threads"],
    config: "debrid.maxConnections",
    what: msg("Caps how many range requests Ether runs at the same time for one open debrid file."),
    impact: msg(
      "More requests can raise speed on a slow host but add load on the debrid service for every open file.",
    ),
    suggestion: msg("Leave at 0, which means 4."),
    default: msg("0, meaning 4."),
    related: ["chunkBytes", "readAheadChunks"],
  },
  realDebridAddSpacingSeconds: {
    label: msg("Real-Debrid add spacing"),
    summary: msg("The shortest time between adds on each Real-Debrid account."),
    tier: "expert",
    aliases: ["rate limit", "real-debrid", "too many requests", "throttle"],
    config: "debrid.realDebridAddSpacingSeconds",
    what: msg(
      "Sets the shortest time between add requests on each Real-Debrid account. Reads such as playback are never delayed by it.",
    ),
    impact: msg(
      "A longer gap slows how fast several titles can be added to one account; a shorter one risks Real-Debrid refusing adds.",
    ),
    suggestion: msg("Leave at 0, which means 20 seconds (the most it accepts is 5 minutes)."),
    default: msg("0, meaning 20 seconds."),
    related: ["realDebridSkipAddNames"],
  },
  realDebridSkipAddNames: {
    label: msg("Skip Real-Debrid adds for names containing"),
    summary: msg(
      "Releases whose name contains one of these are not added to Real-Debrid; Ether tries your next service instead.",
    ),
    tier: "more",
    aliases: ["real-debrid", "skip names", "blacklist torrents", "exclude"],
    config: "debrid.realDebridSkipAddNames",
    what: msg(
      "A release whose name contains one of these texts is not added to a Real-Debrid account, and Ether tries your next debrid service instead. Torrents already on the account are not affected. If an entry has an uppercase letter it must match exactly; otherwise matching ignores case.",
    ),
    impact: msg(
      "Nothing is checked when the list is empty. At most 32 entries of 64 characters each.",
    ),
    bestFor: msg("Names Real-Debrid is known to decline."),
    avoidWhen: msg("You have no other debrid service: those releases then cannot be added at all."),
    default: msg("Empty (nothing is skipped)."),
    related: ["realDebridAddSpacingSeconds"],
  },
  "release-health": {
    label: msg("Release health hub URL"),
    summary: msg("The hub Ether asks about, and reports to, how healthy a Usenet release is."),
    tier: "expert",
    aliases: ["community health", "hub url", "broken nzb", "shared health"],
    config: "usenet.releaseHealth.hubUrl",
    what: msg(
      "Sets the base address of the hub that Ether looks releases up in and reports outcomes to. Only a hub you trust should be used: it receives one-way digests of releases and your enabled Usenet provider host names.",
    ),
    impact: msg(
      "The hub receives no titles, credentials, indexer addresses, NZB files or message IDs, but the digests can link attempts at the same release across servers.",
    ),
    avoidWhen: msg(
      "The field is read-only when your operator supplies it, and does nothing if both hub switches are off.",
    ),
    default: msg("Empty."),
    related: ["release-health-lookup", "release-health-report"],
  },
  "release-health-lookup": {
    label: msg("Look up releases before playback"),
    summary: msg(
      "Asks the release health hub whether a release is known good or bad before Ether plays it.",
    ),
    tier: "essential",
    aliases: ["community", "bad nzb", "broken releases", "nzb health"],
    config: "usenet.releaseHealth.lookup",
    what: msg(
      "Before playing a Usenet release, Ether asks the hub whether it is known good or bad. A release the hub calls unplayable is skipped; one it calls dead is skipped only when the hub's answer is complete.",
    ),
    impact: msg(
      "Each lookup stage shares a 200 ms window across candidates and carries on if the hub is slow or fails, so playback is not held up. Sends digests of the release and your provider host names to the hub.",
    ),
    bestFor: msg("Avoiding releases that other servers found dead."),
    avoidWhen: msg("You do not want to share any release information with a third party."),
    default: msg("Off, unless your operator sets a different default."),
    related: ["release-health", "release-health-report"],
  },
  "release-health-report": {
    label: msg("Report confirmed outcomes to the hub"),
    summary: msg(
      "Tells the hub which releases played fine or turned out broken, so others benefit.",
    ),
    tier: "more",
    aliases: ["share", "community", "broken nzb", "telemetry", "privacy"],
    config: "usenet.releaseHealth.report",
    what: msg(
      "Ether queues a report to the hub when it confirms a release played, is missing from all your providers, or is encrypted or has no playable file. Timeouts, sign-in failures, connection limits and busy servers are not reported.",
    ),
    impact: msg(
      "Runs in a background queue with a two-second request limit, so playback is not delayed. Sends digests, the outcome, the time and your provider host names.",
    ),
    bestFor: msg("Helping other servers that use the same hub."),
    avoidWhen: msg("You do not want to share release information with a third party."),
    default: msg("Off, unless your operator sets a different default."),
    related: ["release-health", "release-health-lookup"],
  },
  "release-health-play-events": {
    label: msg("Publish release play outcomes to Flows"),
    summary: msg(
      "Publishes release play outcomes, including Usenet message IDs, as events a Flow can store or forward.",
    ),
    tier: "expert",
    aliases: ["flows", "automation", "webhook", "play outcomes"],
    config: "usenet.releaseHealth.playEvents",
    what: msg(
      "Makes each Usenet release play outcome available as a Flows trigger, with the release keys, the provider host, the outcome and the message IDs. A Flow can store or forward them, for example with an HTTP webhook action.",
    ),
    impact: msg("Works without a hub. The message IDs are included, which the hub never receives."),
    bestFor: msg("Building your own release log or sharing outcomes with your own service."),
    avoidWhen: msg("No Flow uses the trigger."),
    default: msg("Off, unless your operator sets a different default."),
    related: ["release-health-report"],
  },
  "release-blocklist-urls": {
    label: msg("Release blocklist URLs"),
    summary: msg(
      "Trusted list URLs, one per line, whose blocked releases Ether refreshes in the background.",
    ),
    tier: "essential",
    aliases: ["blacklist", "ban list", "subscribe", "bad releases", "shared blocklist"],
    config: "usenet.releaseHealth.blocklistUrls",
    what: msg(
      "Ether fetches each list at startup, when the addresses change, and every five minutes after. Releases on a list are not picked. A failed refresh keeps the last usable list; removing an address stops using it at once.",
    ),
    impact: msg(
      "Up to 8 addresses, one per line. Each fetch has a five-second limit and 8 MiB limit. Lists without scopes apply to every provider; a scoped row applies only if it covers all your enabled providers.",
    ),
    bestFor: msg("Skipping releases others found dead, without sharing anything."),
    avoidWhen: msg("You do not trust the list owner: a bad list can hide good releases."),
    default: msg("Empty."),
    related: ["release-health-lookup"],
  },
  "usenet-server-load": {
    label: msg("Server load"),
    summary: msg(
      "Whether Ether tries your Usenet accounts in the order shown or spreads requests across them.",
    ),
    tier: "more",
    aliases: ["nntp", "provider connections", "too many connections", "nzb", "newsgroup"],
    config: "usenet.loadMode",
    what: msg(
      "In order tries your accounts by priority, and a lower one only takes requests when a higher one has no free connection. Balanced treats every non-backfill account as one group and sends each request to the least busy. Backfill accounts behave the same in both.",
    ),
    impact: msg(
      "Balanced spreads work across accounts, so the hand-over count on Sources stats stays near zero. In order keeps most traffic, and data use, on the first account.",
    ),
    bestFor: msg(
      "Balanced: several comparable unlimited accounts. In order: a second account you only want for overflow.",
    ),
    avoidWhen: msg("Balanced when one account is metered or limited."),
    suggestion: msg(
      "Use Balanced only when you pay for several comparable unlimited accounts; otherwise leave on In order.",
    ),
    default: msg("In order."),
    related: ["usenet-server-backfill", "usenet-server-backbone"],
  },
  "usenet-streaming-speed": {
    label: msg("Streaming speed"),
    summary: msg(
      "The streaming speed profile: how many articles Ether downloads at once for playback.",
    ),
    tier: "more",
    aliases: ["nntp", "nzb", "buffering", "usenet speed", "articles"],
    what: msg(
      "Picks how many articles Ether downloads at once for playback. Each article (about 700 KB) holds one provider connection and arrives at about 1 to 3 MB/s, so a stream's speed is roughly the number in flight times that. Changes apply at once; each value at 0 keeps its default.",
    ),
    impact: msg(
      "Higher values use more connections and bandwidth per viewer. Raising them past your accounts' connections gains nothing.",
    ),
    bestFor: msg("Raise when starts or seeks are slow while the line is mostly idle."),
    avoidWhen: msg(
      "Lower when accounts have few connections, a provider reports too many connections, or a downloader shares the line.",
    ),
    suggestion: msg(
      "Standard suits lines up to about 300 Mbit/s and 20 to 50 connections. Fast connection (32 read-ahead, 32 per read, 16 buffer fill, 50% background share) suits a gigabit line with 100 or more connections that nothing else uses.",
    ),
    default: msg("Standard."),
    related: [
      "usenet-speed-profile",
      "usenet-read-ahead-per-stream",
      "usenet-articles-per-read",
      "usenet-buffer-fill",
      "usenet-background-share",
    ],
  },
  serveArticlePrefix: {
    label: msg("Send article starts early"),
    summary: msg(
      "After a seek, sends the start of the article the player waits for before the article is checked.",
    ),
    tier: "expert",
    aliases: ["nntp", "nzb", "first bytes", "fast start", "usenet"],
    config: "usenet.serveArticlePrefix",
    what: msg(
      "After a seek, Ether sends the decoded start of the article the player is waiting on while the rest arrives, before the article's checksum is checked. The rest of the answer and anything stored in the cache still wait for the check, and if the checked article differs from what was sent, the response is ended.",
    ),
    impact: msg(
      "Can shorten the first byte after a seek; a bad article can cut the response off mid-way.",
    ),
    avoidWhen: msg("Playback is already quick to seek."),
    default: msg("Off."),
  },
  stagedHealth: {
    label: msg("Start playback before the Usenet check finishes"),
    summary: msg(
      "Lets Play start once the opening of a release is confirmed, while the rest of its health check finishes in the background.",
    ),
    tier: "expert",
    aliases: ["nntp", "nzb", "health check", "fast start", "staged", "usenet"],
    config: "usenet.stagedHealth",
    what: msg(
      "Before Play, Ether checks the opening articles, the last article and a share of a spread sample of the release. The rest of the sample is checked in the background, and a release whose background check finds a missing article is marked damaged like a failed check. When the earlier pass has expired, a smaller quick re-check gates Play instead. A file is played directly only after the background verdict; a session Ether transcodes may switch to another release part-way.",
    ),
    impact: msg(
      "Shortens the wait before playback starts; a release with a missing article further in can start and then be replaced mid-play.",
    ),
    bestFor: msg("Slow Usenet checks on large releases."),
    avoidWhen: msg("You would rather wait for the full check than risk a switch during playback."),
    default: msg("Off."),
  },
  "usenet-repair": {
    label: msg("Repair missing pieces"),
    summary: msg(
      "Whether Ether fetches a little extra during playback to fill gaps in a Usenet video.",
    ),
    tier: "more",
    aliases: ["par2", "nzb", "missing articles", "corrupt", "incomplete download"],
    config: "usenet.repair.enabled",
    what: msg(
      "Turns on PAR2 repair for Usenet video: when a piece is missing or corrupt, Ether fetches extra recovery data in the background and rebuilds it while playback carries on. Provider backfill runs first, and nothing reaches the cache until the rebuilt data checks out.",
    ),
    impact: msg(
      "Uses extra download (up to the budget per attempt) and some CPU only when damage is found. With repair on, a stream's start reads ahead up to 32 MiB.",
    ),
    bestFor: msg("Releases with occasional missing pieces on every provider."),
    avoidWhen: msg("Your accounts have little data allowance."),
    default: msg("Off."),
    related: ["usenet-repair-enable", "usenet-repair-budget", "usenet-repair-remember"],
  },
  "addon-streams-open-links": {
    label: msg("Let availability checks open add-on streams"),
    summary: msg("Lets the file check behind a detail page open an on-demand add-on link."),
    tier: "expert",
    aliases: ["stremio", "addon", "aiostreams", "torrentio", "on demand"],
    config: "resolver.openOnDemandAddonStreams",
    what: msg(
      "Lets the file check behind a detail page open an on-demand add-on link. Opening such a link can make the add-on fetch, import or download the release. It applies only to that check: warm-ups, prefetch, discovery and idle background work keep refusing.",
    ),
    impact: msg(
      "Off, an undecided check never hides Play. On, the check can trigger downloads on the add-on's side.",
    ),
    avoidWhen: msg("Your add-on bills or limits per download."),
    default: msg("Off."),
  },
  definitionsUrl: {
    label: msg("Definitions source"),
    summary: msg("Where Ether downloads built-in site definitions from."),
    tier: "expert",
    aliases: ["indexer definitions", "cardigann", "prowlarr", "jackett", "site definitions"],
    config: "indexerSites.definitionsUrl",
    what: msg(
      "Sets a folder of site definitions you trust and have the right to use: a GitHub folder, raw folder or contents API address, or a URL returning a plain list of definition files. Ether reads the list only when you add a site and downloads a definition when you pick it. Ether ships no definitions.",
    ),
    impact: msg(
      "Empty means definitions are added by upload only. Update definitions re-downloads those that came from this source.",
    ),
    default: msg("Empty (upload only)."),
    related: ["flareSolverrUrl"],
  },
  flareSolverrUrl: {
    label: msg("FlareSolverr"),
    summary: msg("The FlareSolverr address Ether uses for sites behind a browser challenge."),
    tier: "expert",
    aliases: ["cloudflare", "captcha", "challenge", "indexer blocked", "anti bot"],
    config: "indexerSites.flareSolverrUrl",
    what: msg(
      "Gives Ether the address of your FlareSolverr service, for example http://localhost:8191. Ether asks it to solve a browser challenge only when a site presents one, then reuses the clearance.",
    ),
    impact: msg(
      "Needs FlareSolverr running on your side; nothing is sent to it unless a site presents a challenge.",
    ),
    bestFor: msg("Sites behind a Cloudflare challenge."),
    default: msg("Empty."),
    related: ["definitionsUrl"],
  },
  // Object fields and singleton drawer rows: no tier, always shown.
  "debrid-kind": {
    label: msg("Service"),
    summary: msg("Which debrid service this account belongs to."),
    what: msg(
      "Chooses which debrid service the account belongs to. The list comes from the server, so it matches your build.",
    ),
  },
  "debrid-baseUrl": {
    label: msg("Service address"),
    summary: msg("The web address of this debrid service."),
    what: msg(
      "Overrides the service address. Only services that run at an address you choose (Debridge) read it, and it is required for those; other services ignore it. Must be an http or https address.",
    ),
  },
  "debrid-apiKey": {
    label: msg("API key"),
    summary: msg("The API key from the debrid account's settings."),
    what: msg(
      "The key Ether uses to sign in to the debrid service. An enabled account without a key is rejected.",
    ),
  },
  "debrid-source-id": {
    label: msg("Source ID"),
    summary: msg("The short name that identifies this debrid account."),
    what: msg(
      "The stable name that identifies this account. It must be unique among debrid accounts.",
    ),
  },
  "debrid-priority": {
    label: msg("Priority"),
    summary: msg("Where this debrid account sits in the order; lower numbers are tried first."),
    what: msg("Sets the order accounts are tried in; lower numbers go first."),
    default: msg("Set when you add the account."),
  },
  "debrid-capacity": {
    label: msg("Account capacity"),
    summary: msg("The download speed of this account in Mbps; 0 lets Ether measure it."),
    what: msg(
      "Tells Ether the download speed of this account in Mbps. Ether otherwise estimates it from recent sustained playback reads; the estimate can break ties between similar releases.",
    ),
    suggestion: msg("Leave at 0 to measure automatically unless you know the exact speed."),
    default: msg("0 (measure)."),
  },
  "debrid-spread-plays": {
    label: msg("Use a quieter server when one is busy"),
    summary: msg("Lets a new play move off a TorBox server that other viewers keep busy."),
    what: msg(
      "A new play that would wait for a free connection to its TorBox server moves to a less busy one instead. Ether tests that server first. If a connection frees up sooner, the title stays where it is.",
    ),
    impact: msg(
      "Ether then counts its connection limit for each TorBox server separately, so it can open more connections to TorBox in total.",
    ),
    default: msg("Off."),
  },
  "debrid-more-connections": {
    label: msg("Allow more connections per server"),
    summary: msg("Lets more viewers watch from the same download server at once."),
    what: msg(
      "Raises the limit for each download server from 4 connections to 16 with TorBox, or 32 with Real-Debrid and AllDebrid. The zurg project measured the limit of 32. TorBox recommends 4 or fewer.",
    ),
    default: msg("Off."),
  },
  "debrid-name": {
    label: msg("Name"),
    summary: msg("The name shown for this debrid account."),
    what: msg("The name shown for this account in the console."),
  },
  "usenet-speed-profile": {
    label: msg("Profile"),
    summary: msg("Picks the standard or fast-connection streaming speed settings."),
    what: msg(
      "Selects Standard or Fast connection values for the four streaming numbers. Editing any number yourself makes the profile show as Custom.",
    ),
    related: ["usenet-streaming-speed"],
  },
  "usenet-read-ahead-per-stream": {
    config: "usenet.readAheadParallel",
    label: msg("Read-ahead per stream"),
    summary: msg("How many articles are fetched at once just ahead of each viewer."),
    what: msg(
      "The least number of articles each playing stream fetches at once just ahead of the viewer. Ether raises it by itself up to 64 when a high-bitrate title needs more, and shares connections fairly between streams.",
    ),
    impact: msg(
      "Read-ahead times the number of people watching should stay below your accounts' total connections.",
    ),
    suggestion: msg(
      "Leave at the default of 8 unless starts are slow on an idle line; allowed 1 to 64.",
    ),
    default: msg("8."),
    related: ["usenet-buffer-fill", "usenet-streaming-speed"],
  },
  "usenet-articles-per-read": {
    config: "usenet.readParallel",
    label: msg("Articles per read"),
    summary: msg(
      "How many articles are fetched at once when a title starts or a viewer skips ahead.",
    ),
    what: msg(
      "How many articles one read waits on at once: the first bytes of a play, a seek into a part not downloaded yet, and probing a release.",
    ),
    impact: msg(
      "Higher values make starts and seeks faster on a fast line but use more connections for that moment.",
    ),
    suggestion: msg("Leave at the default of 16; allowed 1 to 64."),
    default: msg("16."),
    related: ["usenet-streaming-speed"],
  },
  "usenet-buffer-fill": {
    config: "usenet.prefetchParallel",
    label: msg("Buffer fill per stream"),
    summary: msg("How many articles fill the buffer and warm the next episode per stream."),
    what: msg(
      "How many articles each stream fetches at once to fill the playback buffer and to warm the opening of the next episode. Filling the buffer uses at most half of the stream's current read-ahead, so raise both together.",
    ),
    impact: msg(
      "Once this or read-ahead is raised, the buffer fills continuously instead of in batches of up to 64 MB.",
    ),
    suggestion: msg("Leave at the default of 4; allowed 1 to 32."),
    default: msg("4."),
    related: ["usenet-read-ahead-per-stream", "usenet-background-share"],
  },
  "usenet-background-share": {
    config: "usenet.prefetchSharePercent",
    label: msg("Background share"),
    summary: msg("The share of each account's connections that buffering may hold."),
    what: msg(
      "The share of each provider's connections that buffer filling and other background downloads may hold at once. Viewers' reads always go first.",
    ),
    suggestion: msg(
      "Raise to 50 to 90 percent when Ether is the only app using the accounts; keep 25 percent or lower when a downloader shares them. Allowed 5 to 90.",
    ),
    default: msg("25 percent."),
    related: ["usenet-buffer-fill"],
  },
  "usenet-repair-enable": {
    label: msg("Enable repair"),
    summary: msg("Turns on filling gaps in a Usenet video during playback."),
    config: "usenet.repair.enabled",
    what: msg("Turns repair on or off. Changes apply to repairs started afterwards."),
    default: msg("Off."),
    related: ["usenet-repair"],
  },
  "usenet-repair-budget": {
    label: msg("Extra download budget"),
    summary: msg("The most extra data Ether may download for one repair."),
    config: "usenet.repair.maxDownloadBytes",
    what: msg(
      "Caps the extra data one repair attempt may download. A request already in flight can overshoot it, and when it is used up the repair stops.",
    ),
    impact: msg("Bounds the extra bandwidth and provider data a damaged release can cost."),
    default: msg("512 MiB per attempt."),
    related: ["usenet-repair-enable"],
  },
  "usenet-repair-remember": {
    label: msg("Remember downloaded data"),
    summary: msg(
      "Keeps repair information after damage is detected when it is worth the memory and CPU.",
    ),
    config: "usenet.repair.summaryRows",
    what: msg(
      "Keeps a bounded set of recovery information from slices that checked out, so later repairs need not read them again after the cache has dropped them. The default adaptive mode starts collecting only after damage and stops if it costs more than five percent of transfer time.",
    ),
    impact: msg(
      "Uses memory and CPU, within the 128 MiB of repair state allowed across the engine.",
    ),
    related: ["usenet-repair-enable"],
  },
  "usenet-server-name": {
    label: msg("Name"),
    summary: msg("The name shown for this Usenet account."),
    what: msg("The name shown for this Usenet account."),
  },
  "usenet-server-host": {
    label: msg("Host"),
    summary: msg("The news server's address."),
    what: msg("The news server address Ether connects to."),
  },
  "usenet-server-port": {
    label: msg("Port"),
    summary: msg("The news server's port."),
    what: msg("The port Ether connects to on the news server."),
  },
  "usenet-server-tls": {
    label: msg("SSL / TLS"),
    summary: msg("Whether Ether connects to this news server over an encrypted connection."),
    what: msg(
      "Encrypts the connection to the news server. Providers publish a separate port for encrypted connections, so change the port with it.",
    ),
  },
  "usenet-server-username": {
    label: msg("Username"),
    summary: msg("The login for this news server."),
    what: msg("The login Ether uses on this news server."),
  },
  "usenet-server-password": {
    label: msg("Password"),
    summary: msg("The password for this news server."),
    what: msg("The password Ether uses on this news server."),
  },
  "usenet-server-connections": {
    label: msg("Connections"),
    summary: msg("How many connections this account allows at once."),
    what: msg(
      "How many connections this account allows at once; Ether never opens more. If the server refuses connections at its limit, Ether learns the limit and stays just below it.",
    ),
    impact: msg("All viewers and background work share these connections."),
    suggestion: msg("Set it to the number your plan allows."),
    related: ["usenet-server-warm-connections", "usenet-background-share"],
  },
  "usenet-server-backfill": {
    label: msg("Backfill only"),
    summary: msg(
      "Keeps this account in reserve for missing articles or when the other accounts are too slow.",
    ),
    what: msg(
      "Keeps this account in reserve for missing articles or when the other accounts are too slow.",
    ),
    avoidWhen: msg("The account is your only one."),
    related: ["usenet-server-load"],
  },
  "usenet-server-id": {
    label: msg("Source ID"),
    summary: msg("The short name that identifies this Usenet account."),
    what: msg("The stable name that identifies this account."),
  },
  "usenet-server-warm-connections": {
    label: msg("Warm connections"),
    summary: msg("How many connections Ether keeps open and ready."),
    what: msg(
      "How many connections Ether keeps dialled and signed in, so Play never pays a cold handshake. 0 uses the Usenet default of 2; a negative number turns the warm floor off for this account. Backfill accounts are never kept warm.",
    ),
    impact: msg("Held connections count against the account's limit even when idle."),
    default: msg("0, meaning the Usenet default of 2."),
    related: ["usenet-server-connections"],
  },
  "usenet-server-backbone": {
    label: msg("Backbone"),
    summary: msg(
      "The backbone network this provider's articles come from, used to avoid asking the same one twice.",
    ),
    what: msg(
      "Names the article store this account shares with others, for example omicron for Newshosting, Easynews and UsenetServer. When one account on a backbone says an article is missing, the others on it count as having said the same and are not asked.",
    ),
    impact: msg(
      "Saves needless requests for downloads and health checks. A damaged copy on one server is not shared. Takes effect at once without dropping connections.",
    ),
    avoidWhen: msg(
      "Accounts whose retention differs: one account's missing then stands for all, and health checks could report an article missing that a longer-retention account still has.",
    ),
    default: msg("Empty (its own store)."),
    related: ["usenet-server-load"],
  },
  "indexer-name": {
    label: msg("Name"),
    summary: msg("The name shown for this indexer."),
    what: msg("The name shown for this indexer."),
  },
  "indexer-site-address": {
    label: msg("Site address"),
    summary: msg("The web address of the indexer site."),
    what: msg(
      "The address of the site Ether runs this indexer against; it defaults to the definition's first address, with alternatives listed under it.",
    ),
  },
  "indexer-protocol": {
    label: msg("Protocol"),
    summary: msg("Whether the indexer returns Usenet or torrent results."),
    what: msg(
      "Whether this indexer's results are Usenet (Newznab) or torrent (Torznab). Torrent results stream through a debrid account.",
    ),
    impact: msg("Torrent results are ignored without an enabled debrid account."),
  },
  "indexer-addon-url": {
    label: msg("Addon URL"),
    summary: msg("The manifest address of the Stremio add-on."),
    what: msg(
      "The install link of the Stremio add-on, https://...manifest.json or stremio://. Its results are torrents. Keep configured links private.",
    ),
  },
  "indexer-addon-order": {
    label: msg("Use the add-on's order"),
    summary: msg("Keeps the add-on's own result order instead of re-ranking its rows."),
    what: msg(
      "Keeps the add-on's own result order among its releases instead of re-ranking them with the quality profile. Compatibility, language, reject and health rules still apply, and indexer priority still orders this source against others.",
    ),
    avoidWhen: msg("You want your quality profile to rank this add-on's releases."),
  },
  "indexer-instance-url": {
    label: msg("Instance URL"),
    summary: msg("The address of your self-hosted indexer instance."),
    what: msg("The address of your self-hosted indexer service."),
  },
  "indexer-url": {
    label: msg("URL"),
    summary: msg("The indexer's API address."),
    what: msg("The base address of the indexer; Ether adds /api."),
  },
  "indexer-api-key": {
    label: msg("API key"),
    summary: msg("The API key for this indexer."),
    what: msg("The key Ether uses to search and download from this indexer. Stored encrypted."),
  },
  "indexer-source-id": {
    label: msg("Source ID"),
    summary: msg("The short name that identifies this indexer."),
    what: msg("The stable name that identifies this indexer."),
  },
  "indexer-priority": {
    label: msg("Priority"),
    summary: msg(
      "All indexers are searched together. Among equally good releases, lower numbers come first.",
    ),
    what: msg(
      "All indexers are searched together. The order decides between equally good releases, and which indexer a post comes from when several list it. Lower numbers come first. Indexers and plugin sources share the same order.",
    ),
  },
  "indexer-language": {
    label: msg("Language"),
    summary: msg("The audio language of the releases this indexer returns."),
    what: msg(
      "Tells Ether the audio language of this indexer's releases, as a tag such as pt-BR. It is used as evidence for a bare DUAL or MULTI release; a language named in the release name always wins. For a built-in site it overrides the definition's own language.",
    ),
    default: msg("Empty (the definition's language, if any)."),
  },
  "indexer-daily-grabs": {
    label: msg("Downloads per day"),
    summary: msg("An optional personal cap on downloads from this indexer per day."),
    what: msg(
      "Caps how many NZB downloads Ether makes from this indexer per UTC day. 0 uses automatic service limits.",
    ),
    default: msg("0 (automatic)."),
  },
  "indexer-request-timeout": {
    label: msg("Request timeout (seconds)"),
    summary: msg("How long Ether waits for this indexer to answer."),
    what: msg(
      "How long Ether waits for this indexer's answer to one request. 0 uses 30 seconds (60 for indexers behind Prowlarr); the most allowed is 300.",
    ),
    impact: msg("A long timeout lets a slow indexer hold up a search."),
    default: msg("0 (30 seconds, 60 behind Prowlarr)."),
  },
  "indexer-movie-categories": {
    label: msg("Movie categories"),
    summary: msg("The indexer categories Ether searches for movies."),
    what: msg("Which indexer categories Ether searches for movies. Empty uses 2000."),
    default: msg("Empty (2000)."),
  },
  "indexer-tv-categories": {
    label: msg("TV categories"),
    summary: msg("The indexer categories Ether searches for shows."),
    what: msg("Which indexer categories Ether searches for shows. Empty uses 5000."),
    default: msg("Empty (5000)."),
  },
  "indexer-request-identity": {
    label: msg("Request identity"),
    summary: msg("Which client identity Ether presents to this indexer, from your identity rules."),
    what: msg(
      "Shows which client identity Ether presents to this indexer. It comes from your identity rules; with none, Ether uses its own honest default User-Agent.",
    ),
    related: ["identity-rule-identify-as"],
  },
  "identity-rule-applies-to": {
    label: msg("Applies to"),
    summary: msg("Which requests an identity rule covers."),
    what: msg(
      "Chooses which requests the rule covers: all searches, one indexer, a host, NZB downloads or torrent downloads.",
    ),
  },
  "identity-rule-indexer": {
    label: msg("Indexer"),
    summary: msg("The indexer an identity rule is limited to."),
    what: msg("Limits the rule to one indexer."),
  },
  "identity-rule-host": {
    label: msg("Host pattern"),
    summary: msg("The host names an identity rule matches."),
    what: msg("Limits the rule to requests to matching host names."),
  },
  "identity-rule-media-type": {
    label: msg("Media type"),
    summary: msg("The kind of request an identity rule matches."),
    what: msg("Limits the rule to movie, tv, music or books requests. Empty matches any."),
  },
  "identity-rule-identify-as": {
    label: msg("Identify as"),
    summary: msg("The client identity Ether presents when this rule matches."),
    what: msg(
      "The client profile Ether presents when the rule matches, such as Sonarr, Radarr, Prowlarr, NZBHydra2, SABnzbd, NZBGet or a browser.",
    ),
  },
  "identity-rule-user-agent": {
    label: msg("User-Agent"),
    summary: msg("The custom User-Agent text sent when this rule matches."),
    what: msg("The custom User-Agent text sent when the rule matches."),
  },
  "identity-rule-choose-indexer": {
    label: msg("Choose an indexer"),
    summary: msg("Picks the indexer to add a rule for."),
    what: msg("Picks the indexer to add a rule for."),
  },
  "site-definition": {
    label: msg("Definition"),
    summary: msg("The site definition behind this indexer, with where it came from."),
    what: msg(
      "Shows the site definition this indexer runs from: its name and id, whether it came from your definitions source (with the date it was updated) or was uploaded, and any warnings about features Ether does not support.",
    ),
  },
  "site-definition-file": {
    label: msg("Definition file"),
    summary: msg("Uploads a site definition file."),
    what: msg(
      "Picks a .yml definition file from your computer. Ether checks it when you install and lists anything it does not support, such as a captcha sign-in or an unknown filter, as a warning beside the definition.",
    ),
  },
  "site-definition-paste": {
    label: msg("Or paste it"),
    summary: msg("Pastes a site definition instead of uploading a file."),
    what: msg(
      "Takes the definition text directly, as an alternative to a file. Install definition sends it to Ether, which checks it and lists unsupported parts as warnings.",
    ),
    avoidWhen: msg(
      "Only install definitions for sites you have the right to use: Ether ships none.",
    ),
  },
  "site-definitions-installed": {
    label: msg("Installed"),
    summary: msg("The site definitions installed, with upload and update actions."),
    what: msg(
      "Counts your installed definitions and how many your indexers use. Upload definition adds one. Update definitions re-downloads every definition that came from your definitions source and installs the ones that changed; uploaded ones are left alone.",
    ),
    impact: msg(
      "Update only touches definitions that came from a source, and is unavailable when none did. A definition an indexer uses cannot be removed.",
    ),
    related: ["definitionsUrl"],
  },
  "plugin-indexer-type": {
    label: msg("Type"),
    summary: msg("What kind of source this plugin indexer is."),
    what: msg(
      "Shows what kind of source the plugin provides, for example local folders when it serves files directly. Read-only.",
    ),
  },
  "plugin-indexer-abilities": {
    label: msg("Abilities"),
    summary: msg("What this plugin indexer can do."),
    what: msg("Lists what the plugin's source can do, as the plugin declares it. Read-only."),
  },
  "plugin-indexer-limits": {
    label: msg("Limits"),
    summary: msg("The request limits this plugin indexer declares."),
    what: msg(
      "Shows the daily searches and downloads the plugin declares for this source, or Automatic limits when it declares none. Read-only.",
    ),
  },
  "plugin-indexer-requests": {
    label: msg("Requests"),
    summary: msg("How many requests this plugin indexer has used."),
    what: msg(
      "Shows how many requests Ether has made to this source, when usage is recorded. Read-only.",
    ),
  },
  "plugin-indexer-added-by": {
    label: msg("Added by"),
    summary: msg("The plugin that provides this indexer."),
    what: msg(
      "Shows the name and version of the source this indexer comes from, which is normally the plugin that provides it. Read-only.",
    ),
  },
  "plugin-indexer-plugin-id": {
    label: msg("Plugin ID"),
    summary: msg("The ID of the plugin that provides this indexer."),
    what: msg("The identifier of the plugin that provides this indexer. Read-only."),
  },
  "plugin-indexer-status": {
    label: msg("Status"),
    summary: msg("The plugin's health problem, shown only when it has one."),
    what: msg(
      "Shows the plugin's health problem or last error. The row appears only when the plugin has one.",
    ),
  },
  "plugin-indexer-settings": {
    label: msg("Settings"),
    summary: msg("A link to this plugin's settings in Plugins."),
    what: msg(
      "Opens this plugin's settings under Plugins, where its own options live. Only the indexer's on or off switch is set here.",
    ),
  },
  "plugin-source-plugin-id": {
    label: msg("Plugin ID"),
    summary: msg("The ID of the plugin that provides this source."),
    what: msg("The identifier of the plugin that provides this source. Read-only."),
  },
  "plugin-source-status": {
    label: msg("Status"),
    summary: msg("Whether the plugin behind this source is running."),
    what: msg(
      "Shows the plugin's state: Ready, Degraded, Needs attention, or Off when the plugin is disabled.",
    ),
  },
  "plugin-source-abilities": {
    label: msg("Abilities"),
    summary: msg("What this plugin source can do."),
    what: msg("Lists what the plugin source can do, as the plugin declares it. Read-only."),
  },
  "plugin-source-limits": {
    label: msg("Declared limits"),
    summary: msg("The limits this plugin source declares."),
    what: msg(
      "Shows the daily searches and grabs the plugin declares for this source. The row appears only when it declares some.",
    ),
  },
  "prowlarr-tags": {
    label: msg("Tags"),
    summary: msg("Limits a Prowlarr import to indexers with these tags; empty uses every indexer."),
    config: "prowlarr.tags",
    what: msg(
      "Limits the import to Prowlarr indexers that carry at least one of the chosen tags. Empty imports every enabled Usenet and torrent indexer.",
    ),
    impact: msg(
      "With tags chosen and Prowlarr enabled with its address and key filled in, Ether also refreshes the saved connection on save and every 15 minutes in the background, the first time about a minute after start. With none, the import is manual and additive.",
    ),
    default: msg("Empty (every indexer)."),
  },
};
