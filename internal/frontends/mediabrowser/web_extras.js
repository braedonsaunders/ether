// Sign a person in with the owner's single sign-on. The server adds the
// marker only when someone opens this page in an ordinary browser while
// automatic sign-in is on (never in the Jellyfin apps, a desktop player, a
// TV or with ?local=1). The viewer portal signs them in with the provider
// and opens Jellyfin Web again, signed in.
(function () {
  "use strict";

  const marker = document.querySelector('meta[name="ether-sso"]');
  if (!marker) return;
  try {
    const target = new URL(marker.getAttribute("content") || "");
    if (target.protocol !== "https:") return;
    let saved;
    try {
      saved = JSON.parse(localStorage.getItem("jellyfin_credentials") || "{}");
    } catch {
      saved = {};
    }
    const servers = Array.isArray(saved?.Servers) ? saved.Servers : [];
    // Any saved sign-in means this browser already has a session: leave it.
    if (servers.some((server) => server && server.AccessToken)) return;
    // One automatic attempt per tab every few minutes, so a round trip that
    // doesn't end signed in leaves the login screen in place.
    const key = "ether-sso-auto";
    if (Date.now() - Number(sessionStorage.getItem(key) || 0) < 5 * 60 * 1000) return;
    sessionStorage.setItem(key, String(Date.now()));
    location.replace(target.href);
  } catch {
    // No storage or no usable address: keep the login screen.
  }
})();

// Hand off Ether's server settings from Jellyfin Web's hash router.
(function () {
  "use strict";

  const targets = {
    "": "/server",
    settings: "/server",
    networking: "/server",
    branding: "/apps/jellyfin",
    users: "/viewers",
    libraries: "/libraries",
    playback: "/playback",
    livetv: "/livetv",
    "livetv/recordings": "/livetv?settings=1",
    recordings: "/livetv?settings=1",
    plugins: "/plugins",
    backups: "/maintenance/backups",
    logs: "/problems/logs",
    tasks: "/maintenance/schedule",
    devices: "/activity",
    activity: "/activity",
    keys: "/apps/jellyfin",
  };
  let attempted;
  let watching = false;
  const startup = new MutationObserver(check);

  async function check() {
    const hash = location.hash;
    const match = /^#\/dashboard(?:\/(livetv\/recordings|[^/?#]*))?(?:[/?#]|$)/i.exec(hash);
    const section = match?.[1]?.toLowerCase() ?? "";
    const target = match && Object.prototype.hasOwnProperty.call(targets, section) && targets[section];
    const client = window.ApiClient;
    try {
      const token = target && client?.accessToken?.();
      if (watching && (!target || token)) {
        startup.disconnect();
        watching = false;
      }
      if (!target) {
        attempted = undefined;
        return;
      }
      if (!token) {
        if (!watching) {
          startup.observe(document.body, { childList: true, subtree: true });
          watching = true;
        }
        return;
      }
      const endpoint = new URL(client.getUrl("Ether/WebExtras"), location.href);
      const web = location.pathname.lastIndexOf("/web/");
      if (
        web < 0 ||
        endpoint.origin !== location.origin ||
        endpoint.pathname !== location.pathname.slice(0, web) + "/Ether/WebExtras"
      ) return;
      if (attempted?.hash === hash && attempted.client === client && attempted.token === token) return;
      attempted = { hash, client, token };
      const request = attempted;
      const reply = await client.getJSON(endpoint.href);
      if (
        attempted === request && reply?.console &&
        location.hash === hash && window.ApiClient === client && client.accessToken() === token
      ) {
        location.replace(reply.console + target);
      }
    } catch {
      // Leave Jellyfin Web in control if startup or the request fails.
    }
  }

  // Jellyfin uses pushState for in-app hash changes. Older browser engines
  // lack the Navigation API, so observe changes after the history call.
  if (window.navigation) {
    window.navigation.addEventListener("currententrychange", check);
  } else {
    for (const method of ["pushState", "replaceState"]) {
      const original = history[method];
      history[method] = function (...args) {
        const result = original.apply(this, args);
        queueMicrotask(check);
        return result;
      };
    }
    window.addEventListener("hashchange", check);
    window.addEventListener("popstate", check);
  }
  window.addEventListener("pageshow", (event) => {
    if (event.persisted) attempted = undefined;
    check();
  });
  check();
})();
