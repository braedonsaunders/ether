import { msg } from "../../i18n";
import type { Explain } from "./index";

/**
 * General (server), Maintenance, Problems, Notifications and Cluster settings.
 * Full explanations written in stage F.
 */
export const entries: Record<string, Explain> = {
  // ---- General ---------------------------------------------------------------
  friendlyName: {
    label: msg("Server name"),
    summary: msg("How the server appears in apps."),
    tier: "essential",
    aliases: ["hostname", "rename server", "server label", "device name"],
    config: "server.friendlyName",
    what: msg(
      "This is the name Ether gives itself when it registers with Plex and when apps list servers. It must not be empty.",
    ),
    impact: msg("No cost. Apps may show the new name after they next refresh their server list."),
    bestFor: msg(
      "Telling servers apart when you run more than one, or giving a shared server a name your family recognises.",
    ),
    default: msg("Ether."),
  },
  announcement: {
    get label() {
      return t("Announcement");
    },
    get summary() {
      return t("A short note at the top of the home screen in Vela and Jellyfin Web.");
    },
    tier: "essential",
    aliases: ["banner", "home banner", "message", "notice", "news", "motd"],
    config: "server.announcement",
    get what() {
      return t(
        "One line of text, up to 280 characters, shown to every viewer above the rows on the home screen of Vela and of the Jellyfin Web app Ether serves.",
      );
    },
    get impact() {
      return t(
        "No cost. Vela shows a change within a few seconds; Jellyfin Web shows it the next time the page is loaded. Plex, Emby and TV apps don't show it.",
      );
    },
    get bestFor() {
      return t("Telling everyone about planned downtime, new libraries or a movie night.");
    },
    get default() {
      return t("Empty: no announcement.");
    },
  },
  resumeAfterSeconds: {
    label: msg("Keep a resume point after"),
    summary: msg("How many seconds you need to watch before Ether saves your place."),
    tier: "more",
    aliases: ["resume point", "continue watching", "bookmark", "lost place"],
    config: "server.resumeAfterSeconds",
    what: msg(
      "Sets how far into a title (in seconds) a viewer must be before Ether remembers their place as a resume point. 0 keeps the app defaults: one minute for Plex, and 5% of the title for shared progress.",
    ),
    impact: msg(
      "No server cost. A higher value stops short peeks at a title from leaving a resume point.",
    ),
    default: msg("0, the app defaults."),
  },
  pausedStreamMinutes: {
    label: msg("Close a paused stream after"),
    summary: msg("How long Ether keeps a paused stream after the app stops reporting it."),
    tier: "more",
    aliases: ["idle stream", "stuck stream", "paused session", "paused timeout"],
    config: "server.pausedStreamMinutes",
    what: msg(
      "Ether closes a paused stream once this many minutes pass after the app's last report. Many apps keep reporting the pause while they stay on the pause screen, so those streams stay open until the viewer leaves. It accepts 2 to 1440 minutes.",
    ),
    impact: msg(
      "A paused stream does not count toward stream limits. Until it closes it stays in Activity and can resume where it stopped; a short time closes streams whose app went quiet sooner.",
    ),
    suggestion: msg("Keep 30 minutes."),
    default: msg("0, which keeps 30 minutes."),
  },
  startupAnimation: {
    label: msg("Startup animation"),
    summary: msg(
      "Show the animated splash when opening the console. Ether always skips it if your device is set to reduce motion.",
    ),
    tier: "more",
    aliases: ["splash screen", "intro", "loading screen"],
    config: "server.startupAnimation",
    what: msg(
      "Shows an animated splash when the console opens. It applies to every administrator.",
    ),
    impact: msg("Cosmetic only; adds a moment before the console appears."),
    default: msg("On."),
  },
  "server-port": {
    label: msg("Main port"),
    summary: msg("The port apps and the console use to reach Ether."),
    tier: "more",
    aliases: ["32400", "listen port", "port conflict", "tcp port"],
    config: "server.port",
    what: msg(
      "This is the port Ether listens on for Plex apps and, unless you give the console its own port, for this console too. Ether must be reachable on it from every device that plays.",
    ),
    impact: msg(
      "Changing it means every app, bookmark and port-forward that used the old port has to be updated.",
    ),
    avoidWhen: msg("Plex Media Server runs on the same machine: it uses the same port."),
    suggestion: msg(
      "Leave at 32400, the port Plex apps expect, unless something else on the machine already uses it.",
    ),
    default: msg("32400."),
    related: ["consolePort", "bindAddress"],
  },
  allowRemoteConsole: {
    label: msg("Open this console from outside your network"),
    summary: msg(
      "Lets the owner reach this console through your own domain or reverse proxy. Off keeps it to your home network and VPN.",
    ),
    tier: "essential",
    aliases: ["admin from outside", "external console", "owner login", "reverse proxy", "domain"],
    what: msg(
      "When on, the owner console answers clients outside your home network, for example through your own domain or a reverse proxy. Signing in still admits only the owner's Plex account.",
    ),
    impact: msg(
      "The console login page becomes reachable from the internet if your network exposes it. Off, only the home network and VPN reach it.",
    ),
    bestFor: msg("Managing the server while away, through a reverse proxy you already run."),
    avoidWhen: msg(
      "You have no need to manage the server away from home, or you cannot protect the address with HTTPS.",
    ),
    suggestion: msg(
      "Leave off unless you manage the server from outside; use a VPN where you can.",
    ),
    default: msg("Off."),
    related: ["webFrameOrigins", "consolePort"],
  },
  consolePort: {
    label: msg("Owner console port"),
    summary: msg("Serve the console on its own port, separate from the one apps use."),
    tier: "more",
    aliases: ["admin port", "separate port", "console url", "lock down console"],
    config: "server.consolePort",
    what: msg(
      "Serves the owner console on a separate port as well as the main one. It must differ from the main port.",
    ),
    impact: msg("Needs an extra port open on your network, and bookmarks to the console change."),
    bestFor: msg("Keeping the console on a port you do not expose, while apps use the main port."),
    default: msg("0: the console uses the main port."),
    related: ["server-port", "allowRemoteConsole"],
  },
  bindAddress: {
    label: msg("Listen address"),
    summary: msg(
      "0.0.0.0 means every network. This covers Ether’s main port and the Console port if you set one. Apps such as Jellyfin and Emby use their own ports.",
    ),
    tier: "expert",
    aliases: ["0.0.0.0", "interface", "ip address", "localhost only", "listen ip"],
    config: "server.bindAddress",
    avoidWhen: msg("You do not know your network layout: a wrong value can lock out apps."),
    default: msg("0.0.0.0."),
    related: ["server-port"],
  },
  machineIdentifier: {
    label: msg("Machine identifier"),
    summary: msg("Generated on first run; never changes."),
    tier: "expert",
    aliases: ["server id", "uuid", "client identifier"],
    config: "server.machineIdentifier",
    what: msg(
      "A random identifier created on first run that Plex and apps use to recognise this server. It does not change.",
    ),
    avoidWhen: msg("Always leave it alone."),
  },
  webFrameOrigins: {
    label: msg("Sites that may embed this page"),
    summary: msg("Exact addresses allowed to frame the owner page. Empty means nowhere."),
    tier: "expert",
    aliases: ["iframe", "embed", "clickjacking", "x-frame-options", "csp"],
    config: "server.webFrameOrigins",
    what: msg(
      "Lists exact web addresses, with scheme and port but no path or wildcard, that may show the console inside a frame, such as in a dashboard. Empty blocks framing everywhere.",
    ),
    impact: msg("Each listed site can display the console; sign-in is still needed."),
    bestFor: msg("Organizr or another trusted dashboard."),
    avoidWhen: msg("You do not use a dashboard."),
    default: msg("Empty: no framing."),
    related: ["allowRemoteConsole"],
  },
  logLevel: {
    label: msg("Log level"),
    summary: msg("How much detail Ether records in its log."),
    tier: "expert",
    aliases: ["debug", "verbose logging", "troubleshoot", "log noise", "trace"],
    config: "server.logLevel",
    what: msg("Sets how much detail Ether writes to its log: debug, info, warn or error."),
    impact: msg(
      "Debug writes much more and can fill logs faster; error hides most diagnostic clues.",
    ),
    suggestion: msg("Keep info; use debug briefly while chasing a problem."),
    default: msg("Info."),
  },

  // ---- General: how Ether reaches the internet ---------------------------------
  "send-indexers-debrid-and-usenet-through-a-proxy": {
    label: msg("Send sources through a proxy"),
    summary: msg(
      "Routes the traffic you choose below through one proxy. A proxy that is down is not replaced by a direct connection.",
    ),
    tier: "essential",
    aliases: ["socks5", "http proxy", "vpn", "hide ip", "isp blocking"],
    config: "outbound.enabled",
    what: msg(
      "When on, Ether sends the traffic types ticked below through the proxy at the address you give. Update checks, UPnP and remote access are never sent through it. If the proxy is down, those requests fail rather than going direct.",
    ),
    impact: msg(
      "Everything routed adds the proxy's speed and delay. A proxy outage stops the routed sources until it returns.",
    ),
    bestFor: msg("Hiding your home address from indexers and providers with a VPN proxy."),
    avoidWhen: msg("You have no proxy, or it is slow: streams would stall."),
    suggestion: msg("Turn on only with a proxy you trust to stay up; keep the default routes."),
    default: msg("Off."),
    related: [
      "proxy-address",
      "proxy-route-indexers",
      "proxy-route-usenet",
      "names-that-stay-on-this-network",
    ],
  },
  "proxy-address": {
    label: msg("Proxy address"),
    summary: msg("The address of the proxy Ether sends traffic through."),
    tier: "essential",
    aliases: ["socks5", "proxy url", "proxy host", "vpn"],
    config: "outbound.url",
    what: msg(
      "The address of the proxy that routed traffic goes through. Ether uses this one address for every ticked traffic type.",
    ),
    impact: msg("No cost by itself; routed traffic takes the proxy's speed."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "names-that-stay-on-this-network": {
    label: msg("Names that stay on this network"),
    summary: msg("Hostnames or addresses that never go through the proxy."),
    tier: "expert",
    aliases: ["no proxy", "bypass", "exclusions", "local hosts"],
    config: "outbound.bypass",
    what: msg(
      "Extra host names that always connect directly even when the proxy is on. Loopback and private network addresses always connect directly without being listed.",
    ),
    impact: msg(
      "Traffic to these names skips the proxy, so it shows your own address to the remote site.",
    ),
    bestFor: msg(
      "Services on your own network that have a name instead of a private address, such as a NAS.",
    ),
    default: msg("Empty: only loopback and private addresses go direct."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy", "proxy-address"],
  },
  "proxy-route-indexers": {
    label: msg("Indexers and built-in sites"),
    summary: msg("Send indexer and built-in site requests through the proxy."),
    tier: "more",
    aliases: ["torrent sites", "bypass proxy", "search sites"],
    config: "outbound.indexers",
    what: msg(
      "When on, indexer and built-in site requests goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("On."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-addons": {
    label: msg("Stremio addons and plugins"),
    summary: msg("Send Stremio addon and plugin requests through the proxy."),
    tier: "more",
    aliases: ["stremio", "torrentio", "add-ons"],
    config: "outbound.stremio",
    what: msg(
      "When on, Stremio addon and plugin requests goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("On."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-live-tv": {
    label: msg("Live TV and IPTV channels"),
    summary: msg("Send Live TV and IPTV traffic through the proxy."),
    tier: "more",
    aliases: ["iptv", "m3u", "channels through vpn"],
    config: "outbound.liveTV",
    what: msg(
      "When on, IPTV playlists, guides and channel streams goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("On."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-debrid": {
    label: msg("Debrid services and streams"),
    summary: msg("Send debrid service and stream traffic through the proxy."),
    tier: "more",
    aliases: ["real-debrid", "alldebrid", "premiumize", "torbox", "torrin"],
    config: "outbound.debrid",
    what: msg(
      "When on, debrid service and stream traffic goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("On."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-usenet": {
    label: msg("Usenet"),
    summary: msg("Send Usenet traffic through the proxy."),
    tier: "more",
    aliases: ["nzb", "newsgroups", "nntp", "newsreader"],
    config: "outbound.usenet",
    what: msg(
      "When on, Usenet traffic goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("On."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-metadata": {
    label: msg("Metadata, artwork, subtitles and the language model"),
    summary: msg("Send metadata, artwork, subtitle and language model requests through the proxy."),
    tier: "more",
    aliases: ["tmdb", "posters", "opensubtitles", "llm", "ai"],
    config: "outbound.metadata",
    what: msg(
      "When on, metadata, artwork, subtitle and language model requests goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("Off."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-plex-tv": {
    label: msg("Plex account services (plex.tv)"),
    summary: msg("Send Plex account requests through the proxy."),
    tier: "more",
    aliases: ["plex account", "plex login", "plex.tv blocked"],
    config: "outbound.plextv",
    what: msg(
      "When on, Plex account and server-control traffic to plex.tv, such as sign-in and sharing (not what Ether's Plex front end serves) goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("Off."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },
  "proxy-route-extras": {
    label: msg("Trailers and extras"),
    summary: msg("Send trailer and extras downloads through the proxy."),
    tier: "more",
    aliases: ["trailer downloads", "youtube", "bonus content"],
    config: "outbound.extras",
    what: msg(
      "When on, trailer, extras and theme music downloads goes through the proxy. It has an effect only while the proxy switch is on.",
    ),
    impact: msg("That traffic takes the proxy's speed and delay."),
    default: msg("Off."),
    related: ["send-indexers-debrid-and-usenet-through-a-proxy"],
  },

  // ---- Maintenance -------------------------------------------------------------
  maintenanceStart: {
    label: msg("Maintenance window starts"),
    summary: msg("When routine upkeep and automatic updates may begin, in 24-hour local time."),
    tier: "essential",
    aliases: ["quiet hours", "nightly", "upkeep time", "update time", "overnight"],
    config: "updates.maintenanceStart",
    what: msg(
      "Together with the end time, this sets the daily window in local time (24-hour clock) in which Ether does scheduled upkeep and installs automatic updates. If start and end are equal, upkeep may run at any time.",
    ),
    impact: msg(
      "Upkeep and updates can restart the server or use disk and processor, so a quiet time avoids interrupting viewers.",
    ),
    bestFor: msg("Setting the window to when nobody watches, such as overnight."),
    suggestion: msg("Keep the overnight window unless people watch then."),
    default: msg("03:00 to 06:00."),
    related: ["maintenanceEnd", "autoUpdate"],
  },
  maintenanceEnd: {
    label: msg("Maintenance window ends"),
    summary: msg("When the window closes. It may wrap past midnight."),
    tier: "essential",
    aliases: ["quiet hours", "nightly", "upkeep time", "overnight"],
    config: "updates.maintenanceEnd",
    what: msg(
      "The time the daily maintenance window closes, on a 24-hour local clock. The window may run past midnight, for example 23:00 to 02:00.",
    ),
    impact: msg("Work that has not started by this time waits for the next window."),
    default: msg("06:00."),
    related: ["maintenanceStart", "autoUpdate"],
  },
  autoUpdate: {
    label: msg("Install updates automatically"),
    summary: msg("Installs updates during the maintenance window, once nobody is watching."),
    tier: "essential",
    aliases: ["upgrade", "new version", "self update", "release"],
    config: "updates.autoUpdate",
    what: msg(
      "When on, Ether installs new releases by itself inside the maintenance window, once nobody watches or listens on this server and nothing records. A cluster node takes no new streams while it waits, up to the limit set below.",
    ),
    impact: msg(
      "The server restarts to finish an update. It never does that by itself while somebody watches, listens or has paused, or while it records.",
    ),
    bestFor: msg("A server you do not want to check on regularly."),
    avoidWhen: msg("You want to read release notes first or never update during certain periods."),
    suggestion: msg("Leave on with an overnight window; turn off if you update by hand."),
    default: msg("On for new installs."),
    related: ["maintenanceStart", "maintenanceEnd", "maxDrain", "feedUrl"],
  },
  feedUrl: {
    label: msg("Update feed"),
    summary: msg("Where Ether looks for releases. Leave empty for the official feed."),
    tier: "expert",
    aliases: ["update channel", "beta", "release feed", "update server"],
    config: "updates.feedUrl",
    what: msg("The address Ether checks for new releases. Empty uses the official feed."),
    impact: msg(
      "A wrong or untrusted feed can stop updates or install software you did not intend.",
    ),
    bestFor: msg("Mirrors or a private test feed."),
    avoidWhen: msg("You use the official releases."),
    default: msg("Empty (official feed)."),
    related: ["autoUpdate"],
  },
  maxDrain: {
    label: msg("Wait for playback to finish"),
    summary: msg("How long a cluster node waits for its own playback to end before updating."),
    tier: "essential",
    aliases: ["cluster update", "graceful", "drain", "rolling update"],
    config: "updates.maxDrain",
    what: msg(
      "On a cluster node about to install an update, Ether lets no new streams start and waits for the node's own streams to finish. If somebody still watches at this limit, the node serves again and tries later. A standalone server ignores this and waits for idle.",
    ),
    impact: msg(
      "A longer limit lets long films end before the update. A shorter one gives the node back to your viewers sooner.",
    ),
    suggestion: msg(
      "Leave at the default 30 minutes unless films on this node routinely run longer.",
    ),
    default: msg("30 minutes."),
    related: ["autoUpdate", "maintenanceEnd"],
  },
  "back-up-every": {
    label: msg("Back up every"),
    summary: msg("How often Ether makes an automatic backup. 0 turns automatic backups off."),
    tier: "essential",
    aliases: ["schedule", "automatic backup", "snapshot interval", "daily backup"],
    what: msg(
      "Sets how many hours pass between automatic backups; 0 turns them off. The page offers values from 0 to 8760 hours.",
    ),
    impact: msg(
      "Each backup copies the database and settings to disk, so it uses disk space and a little server time.",
    ),
    bestFor: msg("Recovering after a bad update, a disk fault or a wrong change."),
    avoidWhen: msg("You back the data directory up another way and want no extra copies."),
    suggestion: msg("Keep at the default 24 hours."),
    default: msg("24 hours."),
    related: ["snapshots-to-keep", "leave-out-live-tv-media", "backup-password"],
  },
  "snapshots-to-keep": {
    label: msg("Snapshots to keep"),
    summary: msg("How many backups Ether keeps before deleting the oldest."),
    tier: "more",
    aliases: ["backup retention", "old backups", "backup count", "disk full"],
    what: msg(
      "After each backup, Ether keeps this many snapshots and deletes the oldest. It accepts 1 to 365.",
    ),
    impact: msg(
      "Each snapshot takes disk space; kept snapshots on disk are not encrypted and hold the credentials needed to restore the server.",
    ),
    suggestion: msg("Keep the default 7 with a daily backup to cover a week."),
    default: msg("7."),
    related: ["back-up-every", "shared-backup-folder"],
  },
  "leave-out-live-tv-media": {
    label: msg("Leave out Live TV media"),
    summary: msg("Automatic backups skip this media. Manual snapshots include it."),
    tier: "more",
    aliases: ["recordings", "dvr", "backup size", "skip recordings"],
    what: msg(
      "Automatic backups leave out Live TV library media, meaning uploaded reels, videos, sounds, images and fonts. Manual snapshots still include them.",
    ),
    impact: msg(
      "Backups are smaller and quicker; after a restore from an automatic backup that media is missing.",
    ),
    bestFor: msg("Large Live TV media you can upload again."),
    related: ["back-up-every"],
  },
  "shared-backup-folder": {
    label: msg("Shared backup folder"),
    summary: msg("A folder every cluster node reaches at the same path, such as a network share."),
    tier: "more",
    aliases: ["nfs", "smb", "network share", "nas", "cluster backups"],
    what: msg(
      "On a cluster, Ether writes backups to this folder instead of each node's own data folder, so any node can restore them. It must be an absolute path that every node reaches at the same location.",
    ),
    impact: msg(
      "Backups depend on the share being available. Files in it are not encrypted and must be kept private.",
    ),
    bestFor: msg("Clusters with a network share."),
    avoidWhen: msg("A standalone server: it is refused there."),
    default: msg("Empty: each backup stays on the node that made it."),
    related: ["snapshots-to-keep"],
  },
  "backup-password": {
    label: msg("Backup password"),
    summary: msg("Downloaded backups are encrypted with it, and restoring one asks for it again."),
    tier: "essential",
    aliases: ["encrypt backup", "restore password", "lost password", "encryption key"],
    what: msg(
      "Downloaded backups are saved as an encrypted file using this password, at least 12 characters. Ether does not keep it, and restoring that file asks for it again.",
    ),
    impact: msg(
      "Lose the password and the downloaded file cannot be restored. It does not protect snapshots left on the server's disk.",
    ),
    suggestion: msg("Store it in a password manager before you download."),
    related: ["back-up-every"],
  },

  // ---- Problems ----------------------------------------------------------------
  "send-uptime-heartbeat": {
    label: msg("Send uptime heartbeat"),
    summary: msg("Ether pings your monitoring URL once a minute while it is up."),
    tier: "more",
    aliases: ["monitoring", "healthchecks", "uptime kuma", "dead man", "ping"],
    what: msg(
      "While on, Ether sends a request to your monitoring address every minute. Your monitor should alert when these stop, allowing about three minutes.",
    ),
    impact: msg(
      "One small outgoing request a minute. If Ether stops or loses the internet, the pings stop, which is the point.",
    ),
    bestFor: msg("Learning that the server is down from an outside service."),
    default: msg("Off."),
    related: ["secret-heartbeat-url"],
  },
  "secret-heartbeat-url": {
    label: msg("Secret heartbeat URL"),
    summary: msg("The private address Ether pings. Kept private once saved."),
    tier: "more",
    aliases: ["healthchecks", "uptime kuma", "monitoring url", "ping url"],
    what: msg("The address Ether pings. It must be HTTPS and is hidden once saved."),
    impact: msg("Anyone with this address can fake a heartbeat, so treat it as a secret."),
    related: ["send-uptime-heartbeat"],
  },
  localFiles: {
    label: msg("Test files"),
    summary: msg("Full paths to video files on this computer that Plex can play as a test."),
    tier: "expert",
    aliases: ["test video", "sample file", "debug playback", "local path"],
    config: "spike.localFiles",
    what: msg(
      "Full paths to video files on this machine. Ether serves them as a small test library so you can check Plex apps without a source.",
    ),
    impact: msg("For testing only; files are probed with the server's media tools."),
    avoidWhen: msg("Normal use."),
    default: msg("Empty."),
  },

  // ---- Notifications -----------------------------------------------------------
  "email-the-weekly-report": {
    label: msg("Email the weekly report"),
    summary: msg("Sends a weekly summary of what Ether did through your notification channels."),
    tier: "essential",
    aliases: ["digest", "newsletter", "summary email", "notifications"],
    what: msg(
      "Once a week, at the day and time you choose, Ether sends a viewing summary. It goes only to email channels; if none is selected, delivery fails.",
    ),
    impact: msg("One email a week; no streaming cost."),
    bestFor: msg("Owners who like a regular summary without opening the console."),
    avoidWhen: msg("No email channel is set up."),
    related: ["report-viewer"],
  },
  "report-viewer": {
    label: msg("Report viewer"),
    summary: msg("Whose viewing the weekly report covers."),
    tier: "more",
    aliases: ["digest", "weekly summary", "per user report"],
    what: msg("Chooses whose viewing the weekly report covers: everyone, or one viewer."),
    bestFor: msg("A report for one person, such as a household member."),
    related: ["email-the-weekly-report"],
  },

  // ---- Cluster -----------------------------------------------------------------
  clusterWeight: {
    label: msg("Node weight"),
    summary: msg("Share of provider connections this node gets, relative to other nodes."),
    tier: "more",
    aliases: ["load balancing", "multi node", "connection share", "cluster"],
    config: "server.clusterWeight",
    what: msg(
      "When a cluster divides account-wide limits, such as Usenet provider connections, among running nodes, a node with weight 2 gets twice the share of one with weight 1. 0 counts as 1; the limit is 100. It applies to this node only and does nothing on a standalone server.",
    ),
    impact: msg(
      "Too small a weight leaves this node short of connections; too large starves the others.",
    ),
    bestFor: msg("Giving a stronger node more of the shared connections."),
    avoidWhen: msg("Standalone servers."),
    suggestion: msg("Leave at the default unless nodes differ clearly in power."),
    default: msg("1 (0 counts as 1)."),
    related: ["maxDrain"],
  },
};
