import { msg } from "../../i18n";
import type { Explain } from "./index";

/**
 * Apps pages (Overview, Plex, Vela, Jellyfin). Stage B: label, summary, tier
 * and config; stage F added `what` and the rest. Schema-driven fields
 * (PLEX, AWAY, DOWNLOADS groups) are keyed by their field key.
 * Not keyed here: `enabled` ("Allow downloads") and `maxConcurrent` because
 * other schema groups reuse those keys; `allowRemoteConsole` and the Plex
 * `port` row belong to the Server settings.
 */
export const entries: Record<string, Explain> = {
  // Plex: posters, remote access, secure connections, compatibility
  showUnwatchedEpisodeCounts: {
    label: msg("Show unwatched episode counts on show posters"),
    config: "plex.showUnwatchedEpisodeCounts",
    summary: msg(
      "Shows a badge with the number of unwatched episodes on each show poster in Plex apps.",
    ),
    tier: "more",
    aliases: ["badge", "unwatched count", "new episode count", "poster badge"],
    what: msg(
      "On, Plex apps get the number of unwatched episodes for each show and draw it as a badge on the poster. Off, Ether leaves the counts out of its answers, except for the few Plex apps that need them to work.",
    ),
    impact: msg("No extra server load. Affects every Plex app and every viewer."),
    bestFor: msg("Keeping the default look Plex shows on its own server."),
    avoidWhen: msg("Viewers find the badges cluttered on large shows."),
    default: msg("On."),
  },
  remoteAccess: {
    label: msg("Allow remote access"),
    config: "plex.remoteAccess",
    summary: msg(
      "Lets Plex apps reach Ether from outside your network by publishing your public address to plex.tv.",
    ),
    tier: "essential",
    aliases: [
      "away from home",
      "outside network",
      "port forward",
      "wan",
      "external access",
      "plex.tv",
    ],
    what: msg(
      "On, Ether registers its public address with plex.tv so Plex apps outside your home network can find and reach the server. Off, only devices on your network (or a custom address) can connect.",
    ),
    impact: msg(
      "Opens your server to the internet through the forwarded port, so every viewer with access can stream from outside. Uses your upload bandwidth for each remote stream.",
    ),
    bestFor: msg("Viewers who watch away from home with the Plex apps."),
    avoidWhen: msg("Everyone watches at home, or you reach the server only through a VPN."),
    suggestion: msg(
      "Turn on only if someone watches away from home, and keep Secure connections on Preferred or Required.",
    ),
    default: msg("Off."),
    related: ["useUpnp", "publicHost", "publicPort", "secureConnections", "customUrls"],
  },
  useUpnp: {
    label: msg("Map the port automatically (UPnP)"),
    config: "plex.useUpnp",
    summary: msg(
      "Asks your router to forward the port so remote access works without manual setup.",
    ),
    tier: "more",
    aliases: ["port forwarding", "router", "nat", "automatic port"],
    what: msg(
      "With remote access on, Ether asks your router to forward the port to this server and publishes the port the router gave it. Off, you forward the port yourself and set the public port.",
    ),
    impact: msg(
      "Sends port-mapping requests to your router. Does nothing unless Allow remote access is on. Works only if the router supports UPnP.",
    ),
    bestFor: msg("Home routers where you do not want to set up a port forward by hand."),
    avoidWhen: msg("Your router has UPnP turned off or you already forward a fixed port."),
    suggestion: msg(
      "Leave on for a typical home router. Turn off and set Public port if you forward the port by hand.",
    ),
    default: msg("On."),
    related: ["remoteAccess", "publicPort"],
  },
  secureConnections: {
    label: msg("Secure connections"),
    config: "plex.secureConnections",
    summary: msg(
      "How Plex apps encrypt the connection to this server: required, preferred or disabled.",
    ),
    tier: "more",
    aliases: ["https", "ssl", "tls", "encryption", "plex.direct"],
    what: msg(
      "Sets the address types Ether offers to Plex apps. Required tells Plex that apps must use encrypted (https) connections. Preferred offers both and lets apps pick encrypted first. Disabled stops Ether publishing encrypted connections.",
    ),
    impact: msg(
      "Encrypted connections use a certificate: the plex.direct one Ether manages, or your own. Apps that cannot use encrypted connections may fail to connect when Required.",
    ),
    bestFor: msg("Required when every app you use supports encrypted connections."),
    avoidWhen: msg(
      "Disabled on a server reachable from the internet, because streams and sign-in tokens then travel unencrypted.",
    ),
    suggestion: msg(
      "Keep Preferred. Pick Required only after every viewer's app connects over https.",
    ),
    default: msg("Preferred."),
    related: ["remoteAccess", "certFile", "keyFile"],
  },
  trackLatestVersion: {
    label: msg("Report the latest public PMS version"),
    config: "plex.trackLatestVersion",
    summary: msg(
      "Reports the newest public Plex Media Server version instead of the one Ether is verified against.",
    ),
    tier: "expert",
    aliases: ["pms version", "plex update", "newest plex version"],
    what: msg(
      "On, Ether tells Plex apps it is the newest public Plex Media Server version it knows about, instead of the older version its answers were tested against. Plex apps switch features on by server version.",
    ),
    impact: msg(
      "Apps may switch on features Ether does not support yet and show errors or empty screens. No server load.",
    ),
    bestFor: msg("Testing a new Plex app feature that needs a newer server version."),
    avoidWhen: msg("You want the most reliable behaviour for viewers."),
    suggestion: msg("Leave off. Turn on only to test, and turn it back off if an app misbehaves."),
    default: msg("Off."),
    related: ["latestCompatibilityVersion", "compatibilityVersion"],
  },
  latestCompatibilityVersion: {
    label: msg("Latest public PMS version"),
    config: "plex.latestCompatibilityVersion",
    summary: msg("The newest public Plex Media Server version Ether has seen. Read only."),
    tier: "expert",
    aliases: ["pms version", "newest plex version"],
    what: msg(
      "Shows the newest public Plex Media Server version Ether has seen. Ether reports it to Plex apps only when Report the latest public PMS version is on and no override is set.",
    ),
    impact: msg("Display only. No cost."),
    default: msg("Empty until Ether has looked it up."),
    related: ["trackLatestVersion", "compatibilityVersion"],
  },
  compatibilityVersion: {
    label: msg("Compatibility version override"),
    config: "plex.compatibilityVersion",
    summary: msg(
      "Forces the Plex server version Ether reports. Leave empty unless a Plex app refuses to connect.",
    ),
    tier: "expert",
    aliases: [
      "plex version",
      "app refuses to connect",
      "pms version spoof",
      "incompatible plex app",
    ],
    what: msg(
      "A valid version number here is the Plex server version Ether reports to Plex apps. It wins over the tracked latest version and over the built-in tested version. Empty or invalid values are ignored.",
    ),
    impact: msg(
      "Plex apps choose features by this number, so a wrong value can hide features or turn on ones Ether lacks.",
    ),
    bestFor: msg("Working around one Plex app that refuses to connect to the reported version."),
    avoidWhen: msg("Nothing is wrong. The built-in version is the one Ether was tested against."),
    suggestion: msg("Leave empty."),
    default: msg("Empty (Ether reports the version it was tested against)."),
    related: ["trackLatestVersion", "latestCompatibilityVersion"],
  },
  "use-plex-s-metadata-for-plex-apps": {
    label: msg("Use Plex's metadata for Plex apps"),
    config: "plex.usePlexMetadata",
    summary: msg("Plex apps show Plex's own details for matched titles. Other apps stay on TMDB."),
    tier: "more",
    aliases: ["plex agent", "plex posters", "tmdb vs plex", "wrong artwork"],
    what: msg(
      "On, Plex apps show details taken from Plex's own metadata service for titles Ether has matched to Plex. Other apps and the console keep using TMDB. Viewer content limits use the stricter of the TMDB and Plex age ratings.",
    ),
    impact: msg(
      "Uses cached Plex data, so little extra load. Plex apps and other apps can show slightly different titles, summaries or ratings for the same item.",
    ),
    bestFor: msg("Making Plex apps look like they do on a real Plex server."),
    avoidWhen: msg("You want one set of details in every app."),
    suggestion: msg("Leave on."),
    default: msg("On."),
    related: ["showUnwatchedEpisodeCounts"],
  },
  "send-plex-webhooks": {
    label: msg("Send Plex webhooks"),
    config: "plex.disableWebhooks",
    summary: msg("Posts playback notifications to the webhook URLs saved in your Plex account."),
    tier: "more",
    aliases: ["notifications", "tautulli", "webhook url", "playback events"],
    what: msg(
      "On, Ether sends playback notifications to the webhook addresses saved in your Plex account, the way a Plex server does. It sends nothing when the Plex app is off or the server is not signed in to Plex.",
    ),
    impact: msg(
      "One small web request to plex.tv per event. Anything listening on those webhooks (automations, trackers) receives the events.",
    ),
    bestFor: msg("Using tools that listen to Plex webhooks."),
    avoidWhen: msg("You do not use Plex webhooks and want fewer outgoing calls."),
    default: msg("On."),
  },

  // Away from home
  customUrls: {
    label: msg("Custom server URLs"),
    config: "plex.customUrls",
    summary: msg("Extra addresses apps outside your home can use to reach this server."),
    tier: "essential",
    aliases: ["domain", "reverse proxy", "public url", "dns name", "external address"],
    what: msg(
      "Adds your own addresses (for example a reverse proxy name) to the list Ether publishes to plex.tv, so Plex apps outside your home can reach the server there.",
    ),
    impact: msg(
      "Apps will try these addresses, so a wrong one slows the connection. A dead address does not break the others.",
    ),
    bestFor: msg("Servers behind a reverse proxy or with a domain name."),
    avoidWhen: msg("Apps already connect with the automatic addresses."),
    suggestion: msg("Add only addresses that work from outside, such as https://plex.example.com."),
    default: msg("None."),
    related: ["remoteAccess", "publicHost", "publicPort"],
  },
  publicHost: {
    label: msg("Public host name"),
    config: "plex.publicHost",
    summary: msg(
      "Overrides the detected public address, for example with your reverse proxy's name.",
    ),
    tier: "more",
    aliases: ["domain", "dns", "hostname", "reverse proxy name", "external address"],
    what: msg(
      "Replaces the public address Ether detects for itself with this name or IP, and publishes that instead.",
    ),
    impact: msg("A wrong value makes remote apps unable to find the server."),
    bestFor: msg("Servers with a fixed domain name or when the detected address is wrong."),
    avoidWhen: msg("The detected address is correct."),
    default: msg("Empty (Ether detects the address)."),
    related: ["remoteAccess", "publicPort", "customUrls"],
  },
  publicPort: {
    label: msg("Public port"),
    config: "plex.publicPort",
    summary: msg("The port forwarded on your router. 0 uses the server port."),
    tier: "more",
    aliases: ["port forward", "external port", "router port", "nat"],
    what: msg(
      "The port Ether publishes for remote access. 0 uses the same port the server listens on. With automatic port mapping on, the router's port is used when the mapping works.",
    ),
    impact: msg("A port that is not forwarded to this server makes remote apps fail to connect."),
    bestFor: msg("Routers where the outside port differs from the server port."),
    default: msg("0 (same as the server port)."),
    related: ["remoteAccess", "useUpnp", "publicHost"],
  },
  homeNetworks: {
    label: msg("Home networks"),
    config: "server.homeNetworks",
    summary: msg(
      "Public IPs, subnets or host names that count as home for playback, besides private addresses.",
    ),
    tier: "more",
    aliases: ["lan", "local network", "subnet", "cidr", "at home", "remote vs local"],
    what: msg(
      "Lists extra addresses, networks or host names Ether counts as at home when it decides how to play something, in addition to private addresses.",
    ),
    impact: msg(
      "Clients on these networks are treated like local devices. Listing a network that is really remote gives it local treatment.",
    ),
    bestFor: msg(
      "A home connection whose public address devices see, for example through a VPN or hairpin routing.",
    ),
    avoidWhen: msg("All your devices are on private addresses."),
    default: msg("None."),
    suggestion: msg("Away networks take priority over Home networks."),
    related: ["awayNetworks", "trustedProxyCIDRs"],
  },
  awayNetworks: {
    label: msg("Away networks"),
    config: "server.awayNetworks",
    summary: msg("Treat these addresses as away for playback, even on a private network."),
    tier: "more",
    aliases: [
      "VPN",
      "WireGuard",
      "FRITZ!Box",
      "Tailscale",
      "OpenVPN",
      "CIDR",
      "IP range",
      "remote",
    ],
    what: msg(
      "Separate entries with commas. Examples include 192.168.178.*, 10.8.0.0/24 and 192.168.178.201-254.",
    ),
    impact: msg(
      "Away rules, bitrate limits and the upload budget apply. Viewers without remote access cannot play.",
    ),
    bestFor: msg("VPN clients with private addresses, such as WireGuard on a FRITZ!Box."),
    avoidWhen: msg("Avoid ranges shared with devices at home."),
    suggestion: msg("Away networks take priority over Home networks."),
    default: msg("None."),
    related: ["homeNetworks", "trustedProxyCIDRs", "rule-where"],
  },
  trustedProxyCIDRs: {
    label: msg("Trusted reverse proxies"),
    config: "server.trustedProxyCIDRs",
    summary: msg("Proxies on other machines whose forwarded client addresses Ether should trust."),
    tier: "expert",
    aliases: ["x-forwarded-for", "nginx", "caddy", "traefik", "real client ip", "reverse proxy"],
    what: msg(
      "Lists the networks of reverse proxies whose forwarded client addresses Ether believes. Without it, Ether sees only the proxy's address for every client.",
    ),
    impact: msg(
      "Trusting too wide a range lets anyone in it fake their address. When the ETHER_TRUSTED_PROXIES environment variable is set, it replaces this list and the field becomes read only.",
    ),
    bestFor: msg("Ether running behind a reverse proxy on another machine."),
    avoidWhen: msg("Clients connect directly."),
    suggestion: msg("List only the exact address or the smallest range of your proxy."),
    default: msg("None."),
    related: ["homeNetworks", "customUrls"],
  },
  certFile: {
    label: msg("Certificate file"),
    config: "plex.certFile",
    summary: msg("Your own TLS certificate. Empty uses the plex.direct certificate Ether manages."),
    tier: "expert",
    aliases: ["ssl certificate", "tls cert", "https certificate", "pem", "letsencrypt"],
    what: msg(
      "Uses your own certificate file for encrypted connections instead of the plex.direct certificate Ether obtains and renews. Set the key file too.",
    ),
    impact: msg("You renew it yourself. An expired certificate breaks encrypted connections."),
    bestFor: msg("Servers with their own domain and certificate."),
    avoidWhen: msg(
      "The managed certificate works. Behind a reverse proxy the proxy holds the certificate.",
    ),
    default: msg("Empty (Ether manages the certificate)."),
    related: ["keyFile", "secureConnections"],
  },
  keyFile: {
    label: msg("Key file"),
    config: "plex.keyFile",
    summary: msg("The private key that matches the certificate file."),
    tier: "expert",
    aliases: ["private key", "ssl key", "tls key", "pem"],
    what: msg(
      "The private key that belongs to the certificate file. Both must be set to use your own certificate.",
    ),
    impact: msg(
      "Must be readable by Ether and match the certificate, or encrypted connections fail.",
    ),
    default: msg("Empty."),
    related: ["certFile", "secureConnections"],
  },

  // Plex downloads
  allowFriends: {
    label: msg("Friends can download"),
    config: "downloads.allowFriends",
    summary: msg(
      "Off lets only you download. A viewer's access policy can still allow or deny it.",
    ),
    tier: "essential",
    aliases: ["offline", "sync", "download permission", "mobile downloads", "viewers download"],
    what: msg(
      "Off, only the owner can download titles for offline use in Plex apps. On, other viewers can too. A viewer's access policy can still allow or deny it for that person.",
    ),
    impact: msg(
      "Each download prepares a file on the server's disk and uses CPU and bandwidth. More viewers means more of both.",
    ),
    bestFor: msg("Family and friends who travel or have poor connections."),
    avoidWhen: msg("Your server is small or your upload is limited."),
    suggestion: msg("Turn on only if friends ask, and set a download limit at the same time."),
    default: msg("Off."),
    related: ["limitUnit", "limitAmount", "noTranscode", "maxConcurrentPerUser", "diskBudgetBytes"],
  },
  limitUnit: {
    label: msg("Download limit counts"),
    config: "downloads.limitUnit",
    summary: msg("Whether the default download limit for viewers counts titles or GB, or is off."),
    tier: "essential",
    aliases: ["download quota", "download cap", "gb per month", "titles per day"],
    what: msg(
      "Picks what the default download limit counts for each viewer except you: titles, GB, or nothing (no limit). A viewer's own policy can replace it.",
    ),
    impact: msg("Limits stop one viewer filling the temporary disk space or your bandwidth."),
    bestFor: msg("Titles for a simple rule, GB when file sizes vary a lot."),
    default: msg("No limit."),
    related: ["limitAmount", "limitPeriod", "allowFriends"],
  },
  limitAmount: {
    label: msg("Download limit amount"),
    config: "downloads.limitAmount",
    summary: msg("How many titles or GB each viewer may download per period. 0 is no limit."),
    tier: "essential",
    aliases: ["download quota", "download cap", "how many downloads", "too many downloads"],
    what: msg(
      "The number of titles or GB each viewer may download in each period. 0 means no limit. The unit and period come from the neighbouring settings.",
    ),
    impact: msg(
      "A viewer who reaches the limit cannot start more downloads until the period resets.",
    ),
    suggestion: msg("Choose a number that fits your upload speed, such as 5 titles a day."),
    default: msg("0 (no limit)."),
    related: ["limitUnit", "limitPeriod"],
  },
  limitPeriod: {
    label: msg("Download limit period"),
    config: "downloads.limitPeriod",
    summary: msg("Whether the download limit resets daily or monthly."),
    tier: "more",
    aliases: ["quota reset", "daily limit", "monthly limit"],
    what: msg("Decides whether a viewer's download count starts again each day or each month."),
    impact: msg("Monthly gives viewers one larger allowance; daily spreads use out."),
    default: msg("Day."),
    related: ["limitUnit", "limitAmount"],
  },
  noTranscode: {
    label: msg("No converting for downloads"),
    config: "downloads.noTranscode",
    summary: msg("Downloads use only a version that needs no video conversion, for every viewer."),
    tier: "more",
    aliases: ["direct play downloads", "no conversion", "no transcoding", "original file"],
    what: msg(
      "Downloads use only a release whose video can be copied without converting it, for every viewer. A viewer's policy can also set this.",
    ),
    impact: msg(
      "Saves a lot of CPU, because Ether only repackages the file. Some titles cannot be downloaded.",
    ),
    bestFor: msg("Servers with little CPU power."),
    avoidWhen: msg("Viewers need downloads in small sizes for phones."),
    suggestion: msg("Turn on for a low-power server."),
    default: msg("Off."),
    related: ["maxHeight", "allowFriends"],
  },
  maxHeight: {
    label: msg("Highest resolution"),
    config: "downloads.maxHeight",
    summary: msg("Caps downloads at this resolution. 0 means no cap."),
    tier: "essential",
    aliases: [
      "download quality",
      "720p",
      "1080p",
      "4k",
      "download resolution",
      "smaller downloads",
    ],
    what: msg(
      "Caps the picture height of prepared downloads. A device asking for less still gets less. With 0 Ether sets no cap, and the device decides how large a download can be; 1080 is only the starting value.",
    ),
    impact: msg("Lower values make smaller files, so less disk space and download time."),
    bestFor: msg("Phones and tablets where 1080p is plenty."),
    avoidWhen: msg("Viewers download to large screens and want 4K, which this cap blocks."),
    suggestion: msg("Keep 1080 for most servers, or 720 to save space."),
    default: msg("1080 (1080p)."),
    related: ["noTranscode", "diskBudgetBytes"],
  },
  maxConcurrentPerUser: {
    label: msg("Downloads at once per viewer"),
    config: "downloads.maxConcurrentPerUser",
    summary: msg("How many downloads one viewer can prepare at the same time. 0 uses 1."),
    tier: "more",
    aliases: ["parallel downloads", "simultaneous downloads", "download queue"],
    what: msg(
      "Sets how many downloads one viewer can have being prepared at once. Others wait in line. 0 uses 1.",
    ),
    impact: msg(
      "Each one uses CPU and disk space on the server. Higher values let one viewer take more of them.",
    ),
    suggestion: msg("Keep 1 on a home server."),
    default: msg("1."),
    related: ["diskBudgetBytes", "allowFriends"],
  },
  diskBudgetBytes: {
    label: msg("Temporary disk space"),
    config: "downloads.diskBudgetBytes",
    summary: msg("Maximum space for prepared downloads. 0 uses the default of 20 GiB."),
    tier: "more",
    aliases: ["download storage", "disk full", "temp space", "download cache size", "free space"],
    what: msg(
      "Caps the total space the prepared download files may use on the server. 0 uses 20 GiB.",
    ),
    impact: msg(
      "Uses disk in the temporary folder until files are fetched or expire. Downloads wait when the budget is full.",
    ),
    bestFor: msg("Raising it when several viewers download large files together."),
    avoidWhen: msg("The temporary disk is small."),
    suggestion: msg(
      "Keep 20 GiB unless the temporary disk is short of space or downloads often wait.",
    ),
    default: msg("20 GiB."),
    related: ["expiry", "maxHeight", "maxConcurrentPerUser"],
  },
  expiry: {
    label: msg("Keep prepared files for"),
    config: "downloads.expiry",
    summary: msg("A finished download is deleted after this long if the app has not fetched it."),
    tier: "more",
    aliases: ["download cleanup", "delete old downloads", "download retention", "ttl"],
    what: msg(
      "Deletes a finished download file this long after it is ready if the app has not fetched it.",
    ),
    impact: msg(
      "Shorter frees disk space sooner. A viewer who comes back after it expires has to start the download again.",
    ),
    suggestion: msg("Keep 24 hours."),
    default: msg("24 hours."),
    related: ["diskBudgetBytes"],
  },

  // Connection hub
  "apps-app-port": {
    label: msg("Port"),
    summary: msg("The port this app listens on. Saving switches the listener right away."),
    tier: "more",
    aliases: ["listener port", "change port", "tcp port", "port conflict"],
    what: msg("The port this app answers on. Saving moves it to the new port immediately."),
    impact: msg(
      "Devices and bookmarks using the old port stop working. The port must be between 1 and 65535.",
    ),
    avoidWhen: msg("Another service uses the port."),
    default: msg("Set when the app was first turned on."),
    related: ["publishedAddresses"],
  },
  publishedAddresses: {
    label: msg("Published addresses"),
    summary: msg("Addresses Ether uses in QR codes, invites and share links for this app."),
    tier: "more",
    aliases: ["qr code", "invite link", "share link", "public address", "domain"],
    what: msg(
      "The addresses Ether puts in QR codes, invitations and share links for this app when it has no request to copy the address from. Each is a web address, either a sub-domain or a path under your main domain.",
    ),
    impact: msg(
      "Wrong addresses give viewers links that do not open. The ETHER_PUBLISHED_ADDRESSES setting overrides it per app.",
    ),
    bestFor: msg("Apps served through a reverse proxy under their own name."),
    avoidWhen: msg("Viewers reach the app by the same address you use in the console."),
    default: msg("None."),
    related: ["apps-app-port", "customUrls"],
  },

  // Vela
  "vela-app-name": {
    label: msg("App name"),
    summary: msg("The name shown instead of Vela in the app, browser tab and installed web app."),
    tier: "more",
    aliases: ["rename", "branding", "white label", "pwa name"],
    what: msg(
      "Replaces the name Vela in the app, the browser tab and the installed web app. Empty keeps Vela.",
    ),
    impact: msg(
      "Cosmetic. Browsers may keep the old name on an already installed web app for a while.",
    ),
    bestFor: msg("A branded server for family or friends."),
    default: msg("Vela."),
    related: ["vela-wordmark", "vela-app-icon"],
  },
  "vela-wordmark": {
    label: msg("Wordmark"),
    summary: msg("An image that replaces the text name in Vela's header and sign-in screen."),
    tier: "more",
    aliases: ["logo", "branding", "header image", "white label"],
    what: msg(
      "A picture shown in place of the text name in Vela's header and sign-in screen. PNG, SVG or WebP, up to 512 KB and 1024 by 256 px.",
    ),
    impact: msg("Cosmetic. The file is stored on the server."),
    default: msg("None (the text name is shown)."),
    related: ["vela-app-name", "vela-app-icon"],
  },
  "vela-app-icon": {
    label: msg("App icon"),
    summary: msg("The icon for the browser tab, home screen and installed web app."),
    tier: "more",
    aliases: ["logo", "favicon", "pwa icon", "branding"],
    what: msg(
      "The icon for the browser tab, the home screen and the installed web app. It must be square (PNG, SVG or WebP) and no larger than 512 KB and 1024 by 1024 px.",
    ),
    impact: msg("Cosmetic. Already installed web apps may show the old icon for a while."),
    default: msg("The standard Vela icon."),
    related: ["vela-app-name", "vela-wordmark"],
  },
  "vela-password-sign-in": {
    label: msg("Password sign-in"),
    summary: msg("Lets viewers sign in to Vela with a username and password."),
    tier: "essential",
    aliases: ["login", "username", "credentials", "authentication"],
    what: msg(
      "Off, Vela hides the username and password form, so viewers must use another method.",
    ),
    impact: msg("Turning off every method locks new sign-ins out of Vela."),
    avoidWhen: msg("No other sign-in method is on."),
    suggestion: msg("Leave on, and keep at least one other method on if you turn it off."),
    default: msg("On."),
    related: ["vela-plex-sign-in", "vela-code-sign-in"],
  },
  "vela-plex-sign-in": {
    label: msg("Plex sign-in"),
    summary: msg("Lets viewers sign in to Vela with their Plex account."),
    tier: "essential",
    aliases: ["login", "plex account", "single sign-on", "sso", "authentication"],
    what: msg("Off, Vela hides the Sign in with Plex option. Viewers then use another method."),
    impact: msg("Viewers who only know their Plex login can no longer sign in to Vela."),
    avoidWhen: msg("Your viewers rely on their Plex account."),
    default: msg("On."),
    related: ["vela-password-sign-in", "vela-code-sign-in"],
  },
  "vela-code-sign-in": {
    label: msg("Code sign-in"),
    summary: msg(
      "Lets viewers approve a short code from the portal or another signed-in Vela device.",
    ),
    tier: "essential",
    aliases: ["login", "tv sign in", "device pairing", "pin code", "authentication"],
    what: msg(
      "Lets a viewer sign in on a TV or new device by approving a short code on the viewer portal or on another device already signed in. It needs the viewer portal address to be set up. This is the same switch as Vela's Quick Connect setting, so turning it off turns that off too.",
    ),
    impact: msg("Saves typing a password on a TV."),
    bestFor: msg("TVs and game consoles."),
    default: msg("On."),
    related: ["vela-password-sign-in", "vela-plex-sign-in"],
  },
  "vela-featured-banner": {
    label: msg("Featured banner"),
    summary: msg("Shows featured titles from the viewer's Home rows at the top of Vela."),
    tier: "more",
    aliases: ["hero", "header carousel", "spotlight", "home banner"],
    what: msg(
      "Shows a banner of featured titles taken from the viewer's Home rows at the top of Vela. Off removes the banner.",
    ),
    impact: msg("Cosmetic. Applies to every Vela viewer."),
    default: msg("On."),
    related: ["vela-offer-playlists"],
  },
  "vela-offer-playlists": {
    label: msg("Offer Playlists"),
    summary: msg("Shows Playlists in Vela. Off keeps saved playlists for later."),
    tier: "more",
    aliases: ["hide playlists", "playlist tab"],
    what: msg(
      "Shows Playlists in Vela so viewers can build and play them. Off hides them, and playlists already saved are kept.",
    ),
    impact: msg("Only the display changes; no data is deleted."),
    default: msg("On."),
    related: ["vela-offer-favorites"],
  },
  "vela-offer-favorites": {
    label: msg("Offer Favorites"),
    summary: msg("Shows Favorites in Vela. Saved favorites still shape recommendations when off."),
    tier: "more",
    aliases: ["hide favorites", "favourites", "hearts"],
    what: msg(
      "Shows Favorites in Vela so viewers can mark titles. Off hides them in the app, while saved favorites still shape recommendations.",
    ),
    impact: msg("Only the display changes; no data is deleted."),
    default: msg("On."),
    related: ["vela-offer-playlists"],
  },
  "vela-offer-calendar": {
    label: msg("Offer Calendar"),
    summary: msg("Shows the Calendar tab in Vela."),
    tier: "more",
    aliases: ["upcoming", "release schedule", "hide calendar", "airing"],
    what: msg("Shows the Calendar tab in Vela, with upcoming releases and episodes."),
    impact: msg("Cosmetic. Applies to every Vela viewer."),
    default: msg("On."),
    related: ["vela-featured-banner"],
  },
  "vela-default-skin": {
    label: msg("Default skin"),
    summary: msg("The look viewers start with in Vela. They can choose their own."),
    tier: "more",
    aliases: ["theme", "appearance", "look", "colours"],
    what: msg(
      "Picks the look Vela starts with for every viewer. Viewers can choose their own unless the skin is forced. An unknown or removed skin falls back to Cinematic.",
    ),
    impact: msg("Cosmetic only."),
    suggestion: msg("Keep Cinematic unless you installed a skin you like."),
    default: msg("Cinematic."),
    related: ["vela-force-skin"],
  },
  "vela-force-skin": {
    label: msg("Use this skin for everyone"),
    summary: msg("Locks Vela to the default skin so viewers cannot switch."),
    tier: "more",
    aliases: ["lock theme", "locked appearance", "prevent theme change"],
    what: msg(
      "On, every Vela client uses the default skin and viewers cannot change it. Off, viewers can pick their own.",
    ),
    impact: msg("Cosmetic only. Applies to every viewer."),
    bestFor: msg("A single branded look for everyone."),
    default: msg("Off."),
    related: ["vela-default-skin"],
  },
  "vela-trailer-playback": {
    label: msg("Trailer playback"),
    summary: msg("Plays trailers on the server, or lets apps load them straight from YouTube."),
    tier: "more",
    aliases: ["youtube", "previews", "trailers not playing"],
    what: msg(
      "Server (the default) has Ether prepare and play trailers from the server. The other option lets apps load trailers straight from YouTube when they can.",
    ),
    impact: msg(
      "Server playback uses server CPU and bandwidth for each trailer. Direct from YouTube moves that load to the viewer's device and sends their request to YouTube.",
    ),
    bestFor: msg("Direct from YouTube on a small server or many viewers."),
    avoidWhen: msg("Viewers want no connection to YouTube."),
    default: msg("Server."),
    related: ["vela-channel-preview"],
  },
  "vela-channel-preview": {
    label: msg("Channel preview"),
    summary: msg("When Vela starts a live preview stream while browsing Live TV."),
    tier: "more",
    aliases: ["live tv preview", "channel surfing", "hover preview"],
    what: msg(
      "Chooses when Vela starts a short live preview of a channel while viewers browse Live TV: automatically (the default), only when they press, or never.",
    ),
    impact: msg(
      "Each preview is a live stream that costs server work and a provider connection. Automatic can start several as people scroll.",
    ),
    bestFor: msg("On click or Off if your Live TV source allows few connections."),
    suggestion: msg("Use On click if your provider limits simultaneous streams."),
    default: msg("Automatic."),
    related: ["vela-trailer-playback"],
  },

  // Jellyfin and friends
  "apps-quick-connect": {
    label: msg("Quick Connect"),
    summary: msg("Lets viewers sign in by approving a code in the viewer portal."),
    tier: "essential",
    aliases: ["jellyfin login", "tv sign in", "pairing code", "device login"],
    what: msg(
      "Lets a viewer sign in on an app by entering a code that they approve in the viewer portal, so they need not type a password on a TV. The console shows this switch on the Jellyfin page only.",
    ),
    impact: msg("No server cost."),
    bestFor: msg("TVs and boxes."),
    default: msg("On."),
    related: ["vela-code-sign-in"],
  },
  "jellyfin-web-theme": {
    label: msg("Theme"),
    summary: msg("The colour theme of Jellyfin Web."),
    tier: "more",
    aliases: ["dark mode", "appearance", "colour scheme", "jellyfin look"],
    what: msg(
      "Sets the colours of the Jellyfin web app Ether serves. Other Jellyfin apps keep their own look.",
    ),
    impact: msg("Cosmetic. Applies to every viewer using Jellyfin Web."),
    default: msg("Standard Jellyfin colours."),
    related: ["jellyfin-custom-css"],
  },
  "jellyfin-custom-css": {
    label: msg("Custom CSS"),
    summary: msg("Extra styles applied to Jellyfin Web. Anyone can read them."),
    tier: "expert",
    aliases: ["styling", "stylesheet", "customise", "appearance"],
    what: msg(
      "Adds your own style rules (up to 64 KB) to the Jellyfin web app Ether serves, after the theme. CSS over 64 KB is ignored.",
    ),
    impact: msg(
      "Anyone who opens Jellyfin Web can read it, so do not put secrets in it. Bad rules can make pages hard to read.",
    ),
    bestFor: msg("Small visual tweaks."),
    avoidWhen: msg("You do not know CSS; use a theme instead."),
    default: msg("Empty."),
    related: ["jellyfin-web-theme"],
  },
};
