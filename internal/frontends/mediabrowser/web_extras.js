// Ether extras for the Jellyfin Web app Ether serves. Ether is the server, so
// the server's admin pages live in the Ether console: the dashboard routes
// open the matching console page instead. Account and player settings stay
// in the app. The app's code is untouched, and anything unexpected (no
// ApiClient, no console address, an error) leaves the app as it is.
(function () {
  "use strict";
  // Most specific first; the bare dashboard falls through to /server.
  var ADMIN = [
    [/^\/dashboard\/users(\/|$)/, "/viewers"],
    [/^\/dashboard\/libraries(\/|$)/, "/libraries"],
    [/^\/dashboard\/playback(\/|$)/, "/playback"],
    [/^\/dashboard\/livetv(\/|$)/, "/livetv"],
    [/^\/dashboard\/plugins(\/|$)/, "/plugins"],
    [/^\/dashboard\/backups(\/|$)/, "/maintenance/backups"],
    [/^\/dashboard\/(logs|tasks)(\/|$)/, "/maintenance"],
    [/^\/dashboard\/(devices|activity)(\/|$)/, "/activity"],
    [/^\/dashboard\/keys(\/|$)/, "/apps/jellyfin"],
    [/^\/dashboard(\/|$)/, "/server"],
  ];
  var config = null;
  var loading = null;

  function api() {
    var c = window.ApiClient;
    try {
      return c && typeof c.getJSON === "function" && typeof c.getUrl === "function" && c.accessToken() ? c : null;
    } catch (e) {
      return null;
    }
  }

  // The console address is only sent to the owner.
  function loadConfig() {
    if (config) return Promise.resolve(config);
    var c = api();
    if (!c) return Promise.resolve(null);
    if (!loading) {
      loading = Promise.resolve(c.getJSON(c.getUrl("Ether/WebExtras"))).then(
        function (v) {
          config = v || {};
          return config;
        },
        function () {
          loading = null;
          return null;
        }
      );
    }
    return loading;
  }

  // Jellyfin Web routes are #/page.
  function route() {
    var h = location.hash || "";
    return h.indexOf("#") === 0 ? h.slice(1).split("?")[0] : "";
  }

  function target(r) {
    for (var n = 0; n < ADMIN.length; n++) {
      if (ADMIN[n][0].test(r)) return ADMIN[n][1];
    }
    return "";
  }

  function check() {
    var r = route();
    var to = target(r);
    if (!to) return;
    loadConfig().then(function (c) {
      // The viewer may have moved on while the address loaded.
      if (!c || !c.console || route() !== r) return;
      // Replace, so Back returns to the page before the dashboard.
      location.replace(String(c.console).replace(/\/$/, "") + to);
    });
  }

  // The app's router changes the address with pushState, which fires no
  // event, so watch it.
  var last = null;
  setInterval(function () {
    try {
      var r = route();
      if (r === last) return;
      last = r;
      check();
    } catch (e) {
      // Leave the app alone.
    }
  }, 500);
})();
