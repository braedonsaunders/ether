import { msg, t } from "../../i18n";
import type { Explain } from "./index";

/** Playback pages. Sources: orchestration/artifacts/console-redesign/build/sources-stage1.md */
export const entries: Record<string, Explain> = {
  // ---- Playback > Audio ------------------------------------------------------
  "audio-languages": {
    tier: "essential",
    label: msg("Audio languages"),
    aliases: ["dub", "dubbed", "wrong language", "language", "audio track"],
    summary: msg("The languages you want to hear, in order."),
    what: msg("Ether starts the first language in this list that a file has a sound track for."),
    impact: msg(
      "Changes which sound track starts and which release Ether prefers, so a different release can win. A viewer who sets their own list uses that instead of this one.",
    ),
    bestFor: msg(
      "A household that watches in a language other than the one your library is set up in.",
    ),
    avoidWhen: msg(
      "Everyone watches in the library's language; the empty default already does that.",
    ),
    suggestion: msg(
      "List the languages people actually watch in, most wanted first (for example English, then Japanese).",
    ),
    default: msg("Empty: Ether uses your library's language, English unless you changed it."),
    related: ["prefer-the-original-language"],
  },
  "prefer-the-original-language": {
    tier: "more",
    label: msg("Prefer the original language"),
    aliases: ["original audio", "subbed", "anime", "foreign film", "dub"],
    summary: msg(
      "Plays a title's original spoken language first, so a Japanese film stays Japanese.",
    ),
    what: msg(
      "When a title has its original language as a sound track, Ether starts that one first. Your audio languages come next, as the fallback. It also affects which release ranks higher.",
    ),
    bestFor: msg("Viewers who would rather hear the original with subtitles than a dub."),
    avoidWhen: msg(
      "The household watches dubs, or a title's original language is one nobody understands and subtitles are off.",
    ),
    suggestion: msg("Turn it on if you use subtitles anyway; leave it off if you rely on dubs."),
    default: msg("Off."),
    related: ["audio-languages"],
  },
  "normalize-loudness": {
    tier: "more",
    label: msg("Normalize loudness"),
    aliases: ["volume", "too quiet", "too loud", "loudnorm", "lufs", "volume jumps"],
    summary: msg(
      "Evens out volume between titles, so a quiet film and a loud one play at a similar level.",
    ),
    what: msg(
      "Ether runs the sound through a loudness filter aimed at -16 LUFS (a standard loudness level), with peaks held to -1.5 dB. The result is a steadier volume from one title to the next.",
    ),
    impact: msg(
      "The server has to re-encode the sound instead of passing it on untouched, which uses more server power.",
    ),
    bestFor: msg("When you keep reaching for the volume control between titles."),
    avoidWhen: msg(
      "You pass sound to a receiver that should get the original track (for example lossless or Atmos).",
    ),
    suggestion: msg(
      "Leave off unless volume jumps bother you; turn on for a bedroom or desk setup.",
    ),
    default: msg("Off."),
    related: ["night-mode-compression"],
  },
  "night-mode-compression": {
    tier: "more",
    label: msg("Night mode compression"),
    aliases: ["night mode", "quiet dialogue", "dynamic range", "drc", "volume at night"],
    summary: msg(
      "Narrows the gap between quiet and loud moments, so speech stays clear and explosions are less jarring.",
    ),
    what: msg(
      "Ether applies a compressor to the sound (ratio 4 to 1, with make-up gain) that lifts quiet passages relative to loud ones.",
    ),
    impact: msg("The server has to re-encode the sound instead of passing it on untouched."),
    bestFor: msg("Late-night viewing, or when dialogue is hard to hear."),
    avoidWhen: msg("You want the film's full dynamic range, for example on a home cinema system."),
    suggestion: msg("Turn on for viewers who watch at night; most people leave it off."),
    default: msg("Off."),
    related: ["normalize-loudness", "boost-centre-channel-dialogue"],
  },
  "boost-centre-channel-dialogue": {
    tier: "more",
    label: msg("Boost centre-channel dialogue"),
    aliases: ["dialog", "cant hear speech", "surround downmix", "mumbling", "center channel"],
    summary: msg(
      "Makes speech louder on surround tracks by mixing the centre speaker into left and right.",
    ),
    what: msg(
      "On tracks with six or more channels, Ether mixes the centre channel (where speech sits) into the left and right channels. The result is a two-channel stereo sound.",
    ),
    impact: msg(
      "Only tracks with six or more channels are affected. Surround sound is lost for those tracks, and the server re-encodes the sound.",
    ),
    bestFor: msg("Playing surround films on stereo speakers or a TV where voices are faint."),
    avoidWhen: msg("You have a surround system: you would lose the surround sound."),
    suggestion: msg("Turn on only for viewers on stereo speakers or TV speakers."),
    default: msg("Off."),
    related: ["night-mode-compression"],
  },

  // ---- Playback > Subtitles (household record, not server config) -------------
  "subtitle-languages": {
    label: msg("Subtitle languages"),
    aliases: ["subs", "captions", "cc", "wrong subtitle language"],
    summary: msg("The languages you want subtitles in, in order."),
    tier: "essential",
    what: msg(
      "When Ether picks a subtitle track, it takes the first language in this list that the file has. The same list also decides which languages Ether looks for when it downloads or translates a missing subtitle.",
    ),
    impact: msg(
      "Nothing is converted. A viewer who sets their own list uses that one instead of this one.",
    ),
    bestFor: msg("A household that wants subtitles in a language other than the library's."),
    avoidWhen: msg("Nobody uses subtitles; the setting has no effect while subtitles stay off."),
    suggestion: msg("List the languages people actually read, most wanted first."),
    related: ["show-subtitles", "subtitle-style", "translateMissing"],
  },
  "show-subtitles": {
    label: msg("Show subtitles"),
    aliases: ["subs on", "forced subtitles", "captions", "auto subtitles", "foreign parts"],
    summary: msg("When subtitles turn on by themselves."),
    tier: "essential",
    what: msg(
      "Sets when Ether turns a subtitle track on without being asked. Off unless I turn them on shows only forced subtitles when the audio is in a language you do not use. Forced tracks only shows only forced subtitles for foreign-language parts and signs. Only for foreign audio shows full subtitles when the audio is in another language, and forced ones for foreign parts otherwise. Always on shows subtitles whenever a track in your language is available.",
    ),
    impact: msg(
      "A viewer's manual subtitle choice always wins. Burned-in subtitles make the server re-encode the video, but Ether sends text subtitles alongside the video instead when it can.",
    ),
    bestFor: msg(
      "Always on suits viewers who always read subtitles; Only for foreign audio suits people who watch in a mix of languages.",
    ),
    avoidWhen: msg("Always on is a poor fit for a household that rarely needs subtitles."),
    default: msg("Off unless I turn them on."),
    related: ["subtitle-languages", "subtitle-style"],
  },
  "subtitle-style": {
    label: msg("Subtitle style"),
    aliases: ["sdh", "hearing impaired", "forced", "captions", "subs"],
    summary: msg("Which kind of subtitle track Ether prefers when a title has several."),
    tier: "more",
    what: msg(
      "When a title has more than one subtitle track in your language, Ether prefers the kind chosen here: normal, SDH (for the hearing impaired, with sound descriptions) or forced (only foreign-language parts and signs).",
    ),
    impact: msg("Changes which track starts. No extra server work."),
    bestFor: msg("SDH for viewers who are deaf or hard of hearing."),
    avoidWhen: msg(
      "Titles with a single subtitle track per language, where there is nothing to choose between.",
    ),
    default: msg("Normal."),
    related: ["subtitle-languages", "show-subtitles"],
  },
  translateMissing: {
    label: msg("Translate missing subtitles with AI"),
    aliases: ["machine translation", "no subtitles", "missing subs", "auto translate", "llm"],
    config: "subtitles.translateMissing",
    summary: msg(
      "When no subtitle exists in the viewer's language, translates an existing text track in the background.",
    ),
    tier: "essential",
    what: msg(
      "When playback has started and no subtitle in the viewer's preferred language can be found, Ether translates one of the title's existing text subtitle tracks into that language and attaches it. It runs in the background, so the translated track appears after playback begins.",
    ),
    impact: msg(
      "Uses the AI language service Ether is set up with, which can cost money or quota there. Needs a text subtitle track to translate from. Viewers who picked a subtitle by hand, or turned subtitles off, are skipped.",
    ),
    bestFor: msg(
      "Households that watch foreign titles where providers rarely have subtitles in your language.",
    ),
    avoidWhen: msg(
      "You have no AI language service set up, or do not want machine-translated subtitles.",
    ),
    suggestion: msg(
      "Turn on if viewers regularly hit titles with no subtitles in their language; otherwise leave off.",
    ),
    default: msg("Off."),
    related: ["subtitle-languages", "show-subtitles"],
  },

  // ---- Playback > Streams & transcoding ---------------------------------------
  mediaDelivery: {
    label: msg("Delivery"),
    aliases: ["direct play", "relay", "proxy", "remote playback", "direct stream"],
    config: "server.mediaDelivery",
    summary: msg("Whether apps may play straight from the source or always go through Ether."),
    tier: "essential",
    what: msg(
      "Relay through Ether sends every direct-play file through the server. Auto lets an app fetch the file straight from the source for remote viewers and for local starts on a source that has delivered well before. Redirect to the source sends apps there whenever it can. This setting covers add-on and Debridge files. Real-Debrid, AllDebrid and Premiumize files go direct only once you switch that on for each service, on the debrid account or with ETHER_MEDIA_DELIVERY_PROVIDERS. These always play through Ether: Usenet, because Ether builds the file from news server articles; converted films, because Ether makes them as they play; and TorBox, because its links carry your account's key (only a link without the key can go direct, with torbox=redirect in that variable). So do other debrid services, and any link that is not a plain public HTTPS address, may carry a key, or comes from a source that failed recently.",
    ),
    impact: msg(
      "Direct delivery saves the server's upload bandwidth and can start sooner. Ether does not count that traffic in its bandwidth stats. Remote viewers are relayed anyway when you set an upload speed or a remote bitrate limit, so those limits can apply. Applies to every app.",
    ),
    bestFor: msg("Servers with limited upload bandwidth."),
    avoidWhen: msg(
      "You need every byte to pass through Ether, for example to count it or to apply bandwidth limits.",
    ),
    suggestion: msg(
      "Keep Auto. Choose Relay only if you need all traffic to pass through the server.",
    ),
    default: msg("Auto."),
    related: ["remoteUploadBudgetKbps"],
  },
  defaultStreamLimit: {
    label: msg("Streams per viewer"),
    aliases: [
      "concurrent streams",
      "stream cap",
      "max streams",
      "simultaneous streams",
      "per user limit",
    ],
    config: "server.defaultStreamLimit",
    summary: msg(
      "Default number of simultaneous streams for each viewer. 0 means unlimited; the default is 2.",
    ),
    tier: "essential",
    what: msg(
      "Sets how many streams one viewer can play at the same time. A viewer who is over the limit cannot start another stream. A limit set on the viewer's own page replaces this number, and a viewer set to unlimited ignores it.",
    ),
    impact: msg(
      "Counts against the server-wide limit too. A low number protects the server from one account running many streams, for example a shared login.",
    ),
    bestFor: msg(
      "Households that share logins with friends, to keep one account from using every slot.",
    ),
    avoidWhen: msg("One viewer legitimately watches on several screens at once."),
    suggestion: msg(
      "The default of 2 streams per viewer suits most homes; raise it for a viewer who often watches on three or more screens, or set that viewer's own limit on their page.",
    ),
    default: msg("2 streams per viewer."),
    related: ["maxStreams"],
  },
  maxStreams: {
    label: msg("Server-wide limit"),
    aliases: [
      "concurrent streams",
      "server cap",
      "stream cap",
      "too many streams",
      "usenet connections",
    ],
    config: "server.maxStreams",
    summary: msg(
      "Most streams the whole server plays at once. 0 sets it from your Usenet connections.",
    ),
    tier: "essential",
    what: msg(
      "Caps how many streams the whole server plays at once, across all viewers. With 0, streams that use Usenet are limited to one per eight connections from your enabled main Usenet providers, rounded up; eight is a planning estimate, not a fixed rule. Streams that do not use Usenet, such as Easynews, debrid or local files, are not counted by this automatic limit. With no Usenet connections, 0 means no limit.",
    ),
    impact: msg(
      "Protects the server and your Usenet connections from overload. A viewer over the limit cannot start another stream. A number you set here counts every stream, whatever its source.",
    ),
    bestFor: msg(
      "Servers whose network, processor or provider connections cannot carry many streams.",
    ),
    avoidWhen: msg(
      "You rarely have more than a few viewers; the automatic limit is already enough.",
    ),
    suggestion: msg(
      "Leave at 0 so the limit follows your Usenet connections; set a number only to hold the server below that.",
    ),
    default: msg("0 (automatic)."),
    related: ["defaultStreamLimit", "maxTranscodes"],
  },
  seekPreviews: {
    label: msg("Seek previews"),
    aliases: ["thumbnails", "trickplay", "scrub", "bif", "preview images"],
    config: "transcode.seekPreviews",
    summary: msg("Shows thumbnails while scrubbing."),
    tier: "more",
    what: msg(
      "Ether makes small preview pictures from the video as it plays, and apps show them while a viewer drags the seek bar. The pictures fill in as playback progresses and are kept in the data folder.",
    ),
    impact: msg(
      "Uses some processor time while pictures are made and a little disk space. Turning it off removes the thumbnails from the seek bar.",
    ),
    bestFor: msg("Viewers who skip around in long films."),
    avoidWhen: msg("The server is very low on processor or disk and nobody uses the thumbnails."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["plexMediaDir"],
  },
  plexMediaDir: {
    label: msg("Plex thumbnail folder"),
    aliases: ["plex thumbnails", "bif", "trickplay", "media preview generator", "bundle"],
    config: "transcode.plexMediaDir",
    summary: msg("Reuses seek thumbnails a Plex server already made."),
    tier: "expert",
    what: msg(
      "The Media folder inside a Plex Media Server's data folder. Ether shows the thumbnails stored there for the same local files. It only reads the folder, and the Plex server does not have to be running.",
    ),
    impact: msg(
      "Local files get complete thumbnails right away. Files without a match and streamed titles keep using Ether's own. Seek previews must be on.",
    ),
    bestFor: msg("Running Ether beside a Plex server that uses the same files."),
    avoidWhen: msg("No Plex server has made thumbnails for these files."),
    suggestion: msg(
      "In Docker, mount the folder read-only and enter its path inside Ether's container, for example /plex/Media.",
    ),
    default: msg("Empty (off)."),
    related: ["seekPreviews"],
  },
  seekPreviewsAhead: {
    label: msg("Thumbnails ahead of time"),
    aliases: ["thumbnails", "trickplay", "scrub", "seek previews"],
    config: "transcode.seekPreviewsAhead",
    summary: msg("Makes thumbnails before anyone seeks."),
    tier: "more",
    what: msg(
      "While something plays, Ether makes thumbnails for the parts of the video that are already on the server, one at a time. For titles from a debrid service it also loads small pieces of the rest, up to 2% of the disk cache and 400 MiB per title. With seek previews off, this does nothing.",
    ),
    impact: msg(
      "Each thumbnail takes some processor time. Playing, converting and thumbnails that somebody waits for always go first.",
    ),
    bestFor: msg("Viewers who often skip back or a little ahead."),
    avoidWhen: msg("The server is short of processor time."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["seekPreviews"],
  },
  videoTranscoding: {
    label: msg("Video transcoding"),
    aliases: ["transcode", "reencode", "convert video", "h264", "never transcode"],
    config: "transcode.videoTranscoding",
    summary: msg("Turn off to never re-encode video for movies and shows."),
    tier: "essential",
    what: msg(
      "With Off, Ether never re-encodes video for movies and shows. Direct play, repackaging (remux), and audio or subtitle conversion still work. A title whose video the app cannot play as it is then fails to play, and Ether looks for another version instead. Live TV is not affected.",
    ),
    impact: msg(
      "Removes the heaviest load on the server. Apps that cannot play a file's video get an error or a different version. Also makes Ether prefer releases the device can play directly.",
    ),
    bestFor: msg(
      "A weak server with no hardware acceleration, or a household whose devices play everything directly.",
    ),
    avoidWhen: msg(
      "Some devices cannot play your files' video, or remote viewers need lower bitrates.",
    ),
    suggestion: msg("Leave on unless the server cannot keep up with video conversion."),
    default: msg("On."),
    related: ["hwAccel", "maxTranscodes", "preferDirectVersions", "remoteUploadBudgetKbps"],
  },
  hwAccel: {
    label: msg("Hardware acceleration"),
    aliases: ["gpu", "nvenc", "quick sync", "qsv", "vaapi", "videotoolbox"],
    config: "transcode.hwAccel",
    summary: msg("Which graphics chip converts video when an app cannot play the file as it is."),
    tier: "more",
    what: msg(
      "Automatic uses this computer's graphics chip to convert video when an app cannot play the file as it is. You can pick a specific kind (VideoToolbox, NVENC, Quick Sync, VA-API) or Off to convert with the processor only.",
    ),
    impact: msg(
      "A graphics chip converts video with far less processor use than software does. A wrong choice fails or falls back to the processor.",
    ),
    bestFor: msg("Any server with a graphics chip that supports one of the listed kinds."),
    avoidWhen: msg("Converted video looks wrong or fails to start; then try Off."),
    suggestion: msg("Keep Automatic; pick a specific kind only if detection chooses wrongly."),
    default: msg("Automatic."),
    related: ["vaapiDevice", "maxTranscodes", "videoTranscoding"],
  },
  vaapiDevice: {
    label: msg("VA-API device"),
    aliases: ["intel gpu", "renderd128", "dri", "amd gpu", "va-api"],
    config: "transcode.vaapiDevice",
    summary: msg(
      "The Linux graphics device to convert video with. Leave empty unless conversion fails.",
    ),
    tier: "expert",
    what: msg(
      "Names the Linux graphics device that VA-API conversion uses, for example /dev/dri/renderD128. Empty lets Ether find one itself.",
    ),
    impact: msg("A wrong path stops hardware conversion from working."),
    bestFor: msg("Machines with more than one graphics device, where Ether picks the wrong one."),
    avoidWhen: msg("Conversion already works, and any system that does not use VA-API."),
    suggestion: msg("Leave empty. Set it only if converted video fails to start."),
    default: msg("Empty (automatic)."),
    related: ["hwAccel"],
  },
  maxTranscodes: {
    label: msg("Simultaneous transcodes"),
    aliases: ["concurrent transcodes", "transcode limit", "cpu load", "gpu sessions"],
    config: "transcode.maxTranscodes",
    summary: msg("How many videos can be converted at once."),
    tier: "essential",
    what: msg(
      "Limits how many video conversions run at the same time. When all places are in use, a stream that needs conversion waits for one to free up.",
    ),
    impact: msg(
      "Each conversion uses processor or graphics-chip time. A higher number lets more people convert at once but can make every stream stutter on a weak server.",
    ),
    bestFor: msg(
      "Raising it on a server with a strong graphics chip; keeping it low on a small machine.",
    ),
    avoidWhen: msg("Most devices play your files directly, so conversions are rare."),
    suggestion: msg("Start with Automatic. Use a manual limit to reserve capacity for other work."),
    default: msg("Automatic. Uses 2 until there is a reliable hardware test result."),
    related: ["hwAccel", "maxStreams", "pauseReleaseMinutes", "videoTranscoding"],
  },
  pauseReleaseMinutes: {
    label: msg("Release paused transcodes after"),
    aliases: ["paused stream", "idle transcode", "free encoder", "pause timeout"],
    config: "transcode.pauseReleaseMinutes",
    summary: msg("Minutes before a paused video stream frees its encoder."),
    tier: "more",
    what: msg(
      "When a viewer pauses a converted stream, Ether holds its place for this many minutes. After that it frees the encoder, and the player can resume from the same place when an encoder is available. 0 uses 15 minutes. The range is 0 to 1440.",
    ),
    impact: msg(
      "A longer time keeps a place reserved for people who step away, which can keep others from converting. A shorter time frees the server sooner but means a short wait to resume.",
    ),
    bestFor: msg("A shorter time on a server with few conversion places."),
    avoidWhen: msg("Viewers often pause for long breaks and need an instant resume."),
    suggestion: msg("Keep the 15-minute default."),
    default: msg("0 (15 minutes)."),
    related: ["maxTranscodes"],
  },
  throttleSeconds: {
    label: msg("Throttle buffer (seconds)"),
    aliases: ["buffering", "transcode buffer", "read ahead", "throttling"],
    config: "transcode.throttleSeconds",
    summary: msg("How far ahead of the viewer Ether prepares video before it pauses the work."),
    tier: "more",
    what: msg(
      "Sets how far ahead of the player Ether prepares video before it pauses its work, for every app (16 to 600 seconds; Live TV is not affected). 0 uses the built-in distance: 16 seconds when converting, two minutes when copying.",
    ),
    impact: msg(
      "A larger number survives short network drops but uses more processor, disk and download quota for video that may never be watched.",
    ),
    bestFor: msg("Viewers on shaky connections, where a bigger buffer rides out drops."),
    avoidWhen: msg("The server is short on processor, disk or download quota."),
    suggestion: msg("Keep 0 unless viewers' streams stall on short network drops; then try 60."),
    default: msg("0 (built-in distances)."),
    related: ["maxTranscodes"],
  },
  remoteUploadBudgetKbps: {
    label: msg("Internet upload speed"),
    aliases: [
      "upload bandwidth",
      "remote streaming",
      "bandwidth limit",
      "isp upload",
      "buffering remote",
    ],
    config: "transcode.remoteUploadBudgetKbps",
    summary: msg("Total upload speed available to remote streams. 0 turns the shared budget off."),
    tier: "more",
    what: msg(
      "Tells Ether how much upload speed your connection has for streams to viewers outside your home. Ether keeps about 85% of it for remote streams and shares that between them, lowering a stream's bitrate when needed so they fit. Streams that cannot be converted, and viewers at home, are not capped.",
    ),
    impact: msg(
      "Remote streams may be re-encoded at lower quality so they all fit, which uses server processing power. With a value set, remote viewers are also relayed through Ether instead of going straight to the source.",
    ),
    bestFor: msg("Homes with a modest upload speed and more than one remote viewer."),
    avoidWhen: msg("You have plenty of upload speed, or video transcoding is off."),
    suggestion: msg(
      "Enter your real upload speed in kbps (for example 20000 for 20 Mbps) if remote streams buffer; otherwise leave 0.",
    ),
    default: msg("0 (off)."),
    related: ["mediaDelivery", "videoTranscoding"],
  },
  sourceMaxHeight: {
    label: msg("Enhance sources up to"),
    aliases: ["upscale", "rtx video", "super resolution", "nvidia enhance", "vsr"],
    config: "transcode.rtxVideo.sourceMaxHeight",
    summary: msg("Videos taller than this play normally, without enhancement."),
    tier: "more",
    what: msg(
      "Sets the tallest source video that Ether will enhance (upscale with an NVIDIA RTX graphics card). Anything taller plays as it is. The range is 144 to 2160 pixels of height.",
    ),
    impact: msg(
      "A taller limit lets more titles be enhanced, which uses more graphics-card power.",
    ),
    bestFor: msg("Setting it to the height of your lower-quality videos, such as 720."),
    avoidWhen: msg("Enhancement is off."),
    suggestion: msg("Keep 720 so only low-resolution video is enhanced."),
    default: msg("720 pixels."),
    related: ["targetMaxHeight"],
  },
  targetMaxHeight: {
    label: msg("Enhanced resolution limit"),
    aliases: ["upscale", "4k", "2160p", "rtx video", "super resolution"],
    config: "transcode.rtxVideo.targetMaxHeight",
    summary: msg("The tallest picture enhancement is allowed to produce."),
    tier: "more",
    what: msg(
      "Sets the tallest picture that enhancement may produce. The range is 144 to 2160 pixels of height.",
    ),
    impact: msg("A taller result needs more graphics-card power and more bandwidth to the viewer."),
    bestFor: msg("Matching it to your screens, for example 1080 for a 1080p TV."),
    avoidWhen: msg("Enhancement is off."),
    suggestion: msg("Keep 1080 unless your screens are 4K."),
    default: msg("1080 pixels."),
    related: ["sourceMaxHeight"],
  },
  executablePath: {
    label: msg("NVEnc executable path"),
    aliases: ["nvencc", "nvenc path", "rtx binary"],
    config: "transcode.rtxVideo.executablePath",
    summary: msg("Leave empty and Ether sets this up itself."),
    tier: "expert",
    what: msg(
      "The path to the NVEncC program used for RTX enhancement. Empty makes Ether use its own managed copy or one found on the system path. A path you fill in is never replaced.",
    ),
    impact: msg("A wrong path stops enhancement from working."),
    bestFor: msg("Setups that supply their own NVEncC program."),
    avoidWhen: msg("Enhancement already works."),
    suggestion: msg("Leave empty."),
    default: msg("Empty (Ether manages it)."),
  },
  ffmpegPath: {
    label: msg("ffmpeg path"),
    aliases: ["ffmpeg binary", "custom ffmpeg", "encoder path"],
    config: "transcode.ffmpegPath",
    summary: msg("Leave empty to use the bundled ffmpeg."),
    tier: "expert",
    what: msg(
      "Names the ffmpeg program Ether uses to convert video. Empty uses the copy Ether includes, then one on the system path.",
    ),
    impact: msg(
      "A different build can change which hardware conversions work. A wrong path stops conversion.",
    ),
    bestFor: msg(
      "Setups that need their own ffmpeg build, for example for a special graphics driver.",
    ),
    avoidWhen: msg("Conversion already works."),
    suggestion: msg("Leave empty."),
    default: msg("Empty (bundled ffmpeg)."),
    related: ["ffprobePath"],
  },
  ffprobePath: {
    label: msg("ffprobe path"),
    aliases: ["ffprobe binary", "media info", "probe path"],
    config: "transcode.ffprobePath",
    summary: msg("Leave empty to use the program Ether includes."),
    tier: "expert",
    what: msg(
      "Names the ffprobe program Ether uses to read a file's video and audio details. Empty uses the copy Ether includes.",
    ),
    impact: msg("A wrong path stops Ether from reading file details."),
    bestFor: msg("Setups that supply their own ffprobe."),
    avoidWhen: msg("Everything already works."),
    suggestion: msg("Leave empty."),
    default: msg("Empty (included program)."),
    related: ["ffmpegPath"],
  },
  tempDir: {
    label: msg("Temporary folder"),
    aliases: ["transcode folder", "scratch", "temp files", "disk full", "transcode cache"],
    config: "transcode.tempDir",
    summary: msg("Where converted video is written while it plays."),
    tier: "expert",
    get what() {
      return t(
        'The folder where Ether writes converted video while it plays. Empty uses the folder named "transcode" inside Ether\'s data folder.',
      );
    },
    impact: msg(
      "A slow disk makes converted video start slowly or stutter; a small one can fill up while several streams convert. The user guide advises keeping this on local storage, not a network share.",
    ),
    bestFor: msg(
      "Moving it to a fast local disk, such as an SSD, with room for several converted streams.",
    ),
    avoidWhen: msg("The default folder is already on a fast local disk."),
    suggestion: msg(
      "Leave it unless the data folder is on slow or small storage; then pick a fast local disk.",
    ),
    get default() {
      return t('The "transcode" folder inside the data folder.');
    },
    related: ["maxTranscodes"],
  },
  preferDirectVersions: {
    label: msg("Prefer versions this device can play directly"),
    aliases: ["direct play", "avoid transcoding", "compatible version", "device compatibility"],
    config: "resolver.preferDirectVersions",
    summary: msg("How strongly Ether favours releases the device can play without conversion."),
    tier: "more",
    what: msg(
      "When Ether picks a version automatically, it weighs whether the device can play it without converting. Off ignores that. Prefer gives it a mild weight, Strong a heavy one. Only drops versions that need a video conversion whenever one that plays directly exists.",
    ),
    impact: msg(
      "Stronger settings save server processing power and avoid conversions, but can pick a version you would otherwise rank lower. Only affects the automatic choice, not a version a viewer picks.",
    ),
    bestFor: msg("Servers that struggle with video conversion."),
    avoidWhen: msg("The server converts video easily and you always want the top-ranked release."),
    suggestion: msg(
      "Keep Prefer; choose Strong or Only if the server is weak or video transcoding is off.",
    ),
    default: msg("Prefer."),
    related: ["videoTranscoding", "maxTranscodes"],
  },
  latencyProfile: {
    label: msg("Live TV delay"),
    aliases: ["live delay", "low latency", "buffering", "live tv lag", "stutter"],
    config: "liveTV.latencyProfile",
    summary: msg("How close to live everyone watches. Less delay can mean more interruptions."),
    tier: "more",
    what: msg(
      "Sets how far behind the live broadcast viewers watch. Low aims for about 3 seconds, Automatic about 6 seconds, and Stable about 12 seconds. It applies to every Live TV app.",
    ),
    impact: msg(
      "A shorter delay uses shorter pieces of video, which leaves less room to ride out network slowdowns and can cause more interruptions. A longer delay is smoother but shows the action later.",
    ),
    bestFor: msg("Low for sport on a fast, wired network; Stable for Wi-Fi or remote viewers."),
    avoidWhen: msg("Low on weak Wi-Fi."),
    suggestion: msg("Keep Automatic; choose Stable if Live TV buffers."),
    default: msg("Automatic."),
  },
  "disc-menus": {
    label: msg("Disc menus"),
    aliases: ["dvd", "blu-ray", "bluray", "iso", "bdmv", "disc image"],
    summary: msg("Lets apps open DVD and Blu-ray menus from full-disc copies."),
    tier: "essential",
    what: msg(
      "When a title is a full disc copy (a DVD or Blu-ray image), apps can open the disc's own menus instead of going straight to the film. DVD menus and standard Blu-ray menus work without any download.",
    ),
    impact: msg(
      "Menus are drawn by the server, so using them adds some server work for those sessions. An operator can lock this off for the whole server.",
    ),
    bestFor: msg("Libraries with full-disc copies where you want the original menus."),
    avoidWhen: msg("You have no full-disc copies."),
    suggestion: msg("Leave on if you keep disc copies."),
    default: msg("On."),
    related: ["disc-menus-java"],
  },
  "disc-menus-java": {
    label: msg("Blu-ray Java menus"),
    aliases: ["bd-j", "bluray java", "bdj", "interactive menu"],
    summary: msg("Allows the interactive Java menus some Blu-ray discs use."),
    tier: "more",
    what: msg(
      "Some Blu-ray discs need Java to run their menus. Turning this on downloads about 41 MB and lets Ether run them. Without it, a disc that needs Java plays its main feature instead.",
    ),
    impact: msg(
      "A one-time download of about 41 MB and some server work while a Java menu runs. It depends on Disc menus being on, and an operator can lock it off.",
    ),
    bestFor: msg("Libraries with Blu-ray disc copies whose menus matter."),
    avoidWhen: msg("You only watch the main feature, or have no disc copies."),
    suggestion: msg("Turn on only if a disc you own needs its Java menu."),
    default: msg("Off."),
    related: ["disc-menus"],
  },

  // ---- Playback > Extras and Pre-rolls ----------------------------------------
  themeMusic: {
    label: msg("Theme music"),
    aliases: ["theme song", "tv theme", "background music", "extras"],
    config: "extras.themeMusic",
    summary: msg("Plays a title's theme music on its page."),
    tier: "more",
    what: msg(
      "When extras are on, Ether finds a title's theme music and apps can play it while a viewer is on the title's page.",
    ),
    impact: msg(
      "Uses a little disk and bandwidth to fetch and keep the music. Needs the extras source (a Plex account or a resolver command) to work.",
    ),
    bestFor: msg("Households that enjoy the theme tunes."),
    avoidWhen: msg("You want quiet title pages."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["resolverCommand"],
  },
  resolverCommand: {
    label: msg("Resolver command"),
    aliases: ["yt-dlp", "youtube", "trailers", "trailer source"],
    config: "extras.resolverCommand",
    summary: msg("Command that turns a trailer page into a stream."),
    tier: "expert",
    what: msg(
      "The program (a yt-dlp-compatible tool you install; Ether ships none) that finds a playable video address for a trailer page. Empty turns this source off, and trailers then depend on other sources such as a linked Plex account.",
    ),
    impact: msg(
      "Runs an outside program, without a shell, each time a trailer needs resolving. A missing or wrong command means no trailers from this source.",
    ),
    bestFor: msg("Servers without a linked Plex account that still want trailers."),
    avoidWhen: msg("You do not want Ether to run outside programs."),
    suggestion: msg("Enter yt-dlp if it is installed and you want trailers from video sites."),
    default: msg("Empty (off)."),
    related: ["resolverArgs", "resolverTimeout"],
  },
  resolverArgs: {
    label: msg("Arguments"),
    aliases: ["yt-dlp", "trailer arguments", "format selector"],
    config: "extras.resolverArgs",
    summary: msg("Arguments passed to the resolver command. Empty uses the yt-dlp default."),
    tier: "expert",
    what: msg(
      "The arguments Ether gives the resolver command. {url}, {site}, {key} and {id} are filled in with the trailer's details. Empty uses a yt-dlp default that asks for a direct MP4 address.",
    ),
    impact: msg("Wrong arguments make the command fail, so trailers stop working."),
    bestFor: msg("A resolver tool that is not yt-dlp."),
    avoidWhen: msg("You use yt-dlp."),
    suggestion: msg("Leave empty for yt-dlp."),
    default: msg("Empty (yt-dlp default)."),
    related: ["resolverCommand"],
  },
  resolverTimeout: {
    label: msg("Give up after"),
    aliases: ["trailer timeout", "yt-dlp timeout", "trailer slow"],
    config: "extras.resolverTimeout",
    summary: msg("How long to wait for the resolver command before giving up on a trailer."),
    tier: "expert",
    what: msg(
      "Limits how long Ether waits for one run of the resolver command. When it runs out, that trailer is skipped.",
    ),
    impact: msg(
      "A short time skips slow trailers; a long time makes a stuck command hold up the page.",
    ),
    bestFor: msg("Raising it if your resolver is slow on your connection."),
    avoidWhen: msg("Trailers already load."),
    suggestion: msg("Keep 20 seconds."),
    default: msg("20 seconds."),
    related: ["resolverCommand"],
  },
  trailerCacheMaxBytes: {
    label: msg("Trailer cache limit"),
    aliases: ["trailer disk", "trailer storage", "cached trailers"],
    config: "extras.trailerCacheMaxBytes",
    summary: msg("How much disk trailers may use once opened. 0 uses 512 MiB."),
    tier: "more",
    what: msg(
      "Caps the disk space used to keep trailers after they are opened, so they replay without being fetched again. 0 uses 512 MiB. A negative number turns trailer caching off.",
    ),
    impact: msg(
      "Uses disk up to the limit. Without caching, each trailer view fetches the trailer again.",
    ),
    bestFor: msg("A bigger cache for households that browse many trailers."),
    avoidWhen: msg("Disk is very tight; a negative number turns the cache off."),
    suggestion: msg("Keep the 512 MiB default."),
    default: msg("0 (512 MiB)."),
    related: ["prewarmBytes"],
  },
  prewarmBytes: {
    label: msg("Pre-buffer the feature"),
    aliases: ["instant start", "trailer preload", "slow start", "start faster"],
    config: "extras.prewarmBytes",
    summary: msg("How much of the feature is buffered while its trailer plays. 0 uses 48 MiB."),
    tier: "more",
    what: msg(
      "While a trailer plays, Ether starts loading the beginning of the title so it starts quickly when the viewer chooses Play. The amount is kept between 32 and 64 MiB. 0 uses 48 MiB.",
    ),
    impact: msg(
      "Downloads that much of a title per trailer view, even if the viewer never presses Play.",
    ),
    bestFor: msg("Slow sources, where the start of a title takes a while."),
    avoidWhen: msg("Your source bandwidth or quota is tight."),
    suggestion: msg("Keep the 48 MiB default."),
    default: msg("0 (48 MiB)."),
    related: ["trailerCacheMaxBytes"],
  },
  "skip-intro": {
    label: msg("Skip intro"),
    aliases: ["skip recap", "intro skipper", "opening skip", "skip button"],
    config: "markers.skipIntro",
    summary: msg("Shows a skip button during a title's intro."),
    tier: "essential",
    what: msg(
      "Apps show a skip button during a title's intro or recap. Turn it off to hide that button.",
    ),
    impact: msg(
      "No extra server load. It needs intro times, which Ether looks up from its marker sources.",
    ),
    bestFor: msg("Viewers who skip openings in series."),
    avoidWhen: msg("You never want a skip button."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["skip-credits"],
  },
  "skip-credits": {
    label: msg("Skip credits"),
    aliases: ["end credits", "skip ending", "outro", "next episode button"],
    config: "markers.skipCredits",
    summary: msg("Shows a skip button during the end credits."),
    tier: "essential",
    what: msg("Apps show a skip button during the end credits. Turn it off to hide that button."),
    impact: msg(
      "No extra server load. It needs credit times, which Ether looks up from its marker sources.",
    ),
    bestFor: msg("Viewers who go straight to the next episode."),
    avoidWhen: msg("You never want a skip button."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["skip-intro"],
  },
  postPlay: {
    label: msg("Personal “up next” picks"),
    aliases: ["up next", "autoplay", "recommendations", "what to watch next", "after the movie"],
    config: "personalize.postPlay",
    summary: msg(
      "After a movie or finale, suggests what this viewer is most likely to watch next.",
    ),
    tier: "essential",
    what: msg(
      "After a movie or a series finale, Ether ranks what to watch next for that viewer instead of showing the same related titles to everyone.",
    ),
    impact: msg(
      "Cheap to run. Turning it off gives the plain related-titles list, and also switches off pre-buffering of the top pick.",
    ),
    bestFor: msg("Households where people have different tastes."),
    avoidWhen: msg("You prefer the standard behaviour of a plain media server."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["postPlayPrebuffer"],
  },
  postPlayPrebuffer: {
    label: msg("Pre-buffer the top pick"),
    aliases: ["autoplay", "slow start", "instant next", "up next buffering"],
    config: "personalize.postPlayPrebuffer",
    summary: msg("Warms the first suggestion in the last minutes so it starts instantly."),
    tier: "more",
    what: msg(
      "In the last minutes of a movie or finale, Ether warms up and pre-buffers the first suggested title so it starts at once if the viewer picks it. It only works while personal picks are on.",
    ),
    impact: msg(
      "Fetches part of a title the viewer may never watch, which uses some source bandwidth and, for some sources, quota.",
    ),
    bestFor: msg("Slow sources, where starting a title takes a while."),
    avoidWhen: msg("Source bandwidth or quota is tight."),
    suggestion: msg("Leave on unless quota matters."),
    default: msg("On."),
    related: ["postPlay"],
  },

  // ---- Playback > App compatibility: one app or device override (object fields) -
  "override-dolby-vision-profiles": {
    label: msg("Dolby Vision profiles"),
    summary: msg("The Dolby Vision profiles this app or device can play."),
    what: msg(
      "Replaces the Dolby Vision profiles Ether believes this app or device can play. Ether uses the list when deciding whether a Dolby Vision file can be played as it is or needs converting. An empty list means the device does not play Dolby Vision at all.",
    ),
    impact: msg(
      "A wrong list makes Dolby Vision titles fail to play or be converted when they did not need it. Leaving it unset keeps Ether's built-in list.",
    ),
    bestFor: msg(
      "A device that plays profiles Ether does not know about, or one that cannot show Dolby Vision.",
    ),
    avoidWhen: msg("The app already plays Dolby Vision correctly."),
    suggestion: msg("Leave unset unless Dolby Vision titles misbehave on this device."),
    default: msg("Unset: the built-in list for the app."),
    related: ["override-video-codecs", "override-highest-resolution"],
  },
  "override-subtitles": {
    label: msg("Subtitles"),
    summary: msg("The subtitle formats this app or device can show."),
    what: msg(
      "Replaces the list of subtitle formats Ether believes this app or device can show. Subtitles in a format outside the list are converted, or sent another way, instead of being passed on as they are.",
    ),
    impact: msg("A wrong list leaves subtitles missing or forces conversion."),
    bestFor: msg("An app that shows formats Ether does not expect, or fails on one it does."),
    avoidWhen: msg("Subtitles already show correctly."),
    suggestion: msg("Leave unset unless subtitles fail on this app."),
    default: msg("Unset: the built-in list for the app."),
  },
  "override-video-codecs": {
    label: msg("Video codecs"),
    summary: msg("The video codecs this app or device can play."),
    what: msg(
      "Replaces the list of video codecs Ether believes this app or device can play. A video in a codec outside the list cannot be played as it is, so Ether converts it (or picks another version).",
    ),
    impact: msg(
      "Adding a codec the device cannot really play makes playback fail. Removing one makes Ether convert video that would have played directly, which costs server processing power.",
    ),
    bestFor: msg(
      "A device that plays a codec Ether does not list (to avoid conversion), or one that fails on a listed codec.",
    ),
    avoidWhen: msg("Playback already works."),
    suggestion: msg("Leave unset unless you know the device's real codec support."),
    default: msg("Unset: the built-in list for the app."),
    related: [
      "override-containers",
      "override-audio-codecs",
      "override-highest-resolution",
      "videoTranscoding",
    ],
  },
  "override-audio-codecs": {
    label: msg("Audio codecs"),
    summary: msg("The audio codecs this app or device can play."),
    what: msg(
      "Adds audio codecs to what Ether believes this app or device can play, on top of the built-in list. Audio in a listed codec is passed on as it is instead of being converted.",
    ),
    impact: msg(
      "Avoids audio conversion for those codecs. Adding a codec the device cannot play leaves a title silent.",
    ),
    bestFor: msg(
      "A device that plays a codec such as Dolby or DTS that Ether does not list for it.",
    ),
    avoidWhen: msg("Audio already plays correctly."),
    suggestion: msg("Leave unset unless you know the device plays that codec."),
    default: msg("Unset: the built-in list for the app."),
    related: ["override-video-codecs", "override-containers"],
  },
  "override-containers": {
    label: msg("Containers"),
    summary: msg("The file containers this app or device supports. Replaces the built-in list."),
    what: msg(
      "Replaces the list of file containers (such as MP4 or MKV) the app or device supports. A file in a container outside the list is repackaged or converted instead of played as it is. The list replaces the built-in one, so include every container the app supports.",
    ),
    impact: msg(
      "An incomplete list sends more files through repackaging or conversion, which costs server work. A container the device cannot play makes playback fail.",
    ),
    bestFor: msg("A device that plays containers Ether does not list."),
    avoidWhen: msg("Playback already works."),
    suggestion: msg("Leave unset unless you know exactly which containers the device plays."),
    default: msg("Unset: the built-in list for the app."),
    related: ["override-video-codecs", "override-audio-codecs"],
  },
  "override-highest-resolution": {
    label: msg("Highest resolution it can show"),
    summary: msg("The tallest picture this app or device can show."),
    what: msg(
      "Sets the tallest picture this app or device can show. Ether treats it as a firm limit: video taller than this is converted down, and versions taller than it count as not playing directly.",
    ),
    impact: msg(
      "A low limit makes Ether convert any taller video, which costs server processing power. A limit above what the screen can show wastes it.",
    ),
    bestFor: msg(
      "A device or app that cannot decode 4K, or a screen that is lower resolution than its app claims.",
    ),
    avoidWhen: msg("The app reports its own limit correctly."),
    suggestion: msg(
      "Set it to the device's real screen resolution only if it fails or converts needlessly on taller video.",
    ),
    default: msg("Unset: what the app reports, or the built-in limit."),
    related: ["override-video-codecs", "videoTranscoding"],
  },
};
