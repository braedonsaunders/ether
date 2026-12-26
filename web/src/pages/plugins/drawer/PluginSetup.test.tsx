import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { PluginDetail } from "../types";
import { PluginSetup } from "./PluginSetup";

const apiFetch = vi.hoisted(() => vi.fn());
vi.mock(import("../../../lib/api"), async (original) => ({
  ...(await original()),
  apiFetch,
  errorMessage: String,
  isAbort: (e: unknown) => e instanceof DOMException && e.name === "AbortError",
}));
vi.mock("../../../i18n/react", () => ({ useLocale: () => ({ locale: "en" }) }));
vi.mock("../../../components/pickers", () => ({ useViewers: () => ({ viewers: [] }) }));

afterEach(() => {
  cleanup();
  apiFetch.mockReset();
});

const detail: PluginDetail = {
  id: "sports",
  name: "Sports",
  version: "1.0.0",
  enabled: true,
  verified: true,
  shadow: false,
  autoUpdate: false,
  health: "ok",
  installedAt: 0,
  manifest: { id: "sports", version: "1.0.0", name: "Sports" },
  permissions: {
    lines: [],
    declared: {},
    grants: {},
    needsViewers: false,
    needsFolders: false,
  },
  healthDetail: { status: "ok", restarts: 0, slow: 0, drops: 0, egressBytes: 0 },
  privacy: { declaredHosts: [], observedHosts: {} },
  impact: {
    calls: 0,
    errors: 0,
    p50Ms: 0,
    p95Ms: 0,
    egressBytes: 0,
    kvBytes: 0,
    slow: 0,
    eventDrops: 0,
    restarts: 0,
  },
};

it("only lets owners revoke saved address approvals after an update drops operator access", async () => {
  apiFetch.mockResolvedValue({});
  const onChanged = vi.fn();
  render(
    <PluginSetup
      detail={{
        ...detail,
        version: "2.0.0",
        permissions: {
          ...detail.permissions,
          declared: { network: ["api.example.com"] },
          lines: ["Connects to api.example.com"],
          grants: { operatorHosts: ["api.example.com"], viewers: [7] },
        },
      }}
      onDetail={async () => {}}
      onChanged={onChanged}
      onError={() => {}}
    />,
  );

  expect(await screen.findByText("Nothing to set up. It works as installed.")).toBeInTheDocument();
  expect(screen.queryByRole("textbox", { name: "Server address" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Approve address" })).toBeNull();
  const unused = screen.getByRole("list", { name: "Unused address approvals" });
  expect(within(unused).getByText("api.example.com")).toBeInTheDocument();
  fireEvent.click(within(unused).getByRole("button", { name: "Revoke api.example.com" }));

  await waitFor(() => expect(onChanged).toHaveBeenCalledOnce());
  expect(apiFetch).toHaveBeenCalledWith("/plugins/sports/grants", {
    method: "PUT",
    body: JSON.stringify({ operatorHosts: [], viewers: [7] }),
  });
});

it("draws multiSelect chips from static, runtime, and search options and saves string lists", async () => {
  const schema = {
    groups: [
      {
        key: "general",
        label: "General",
        fields: [
          {
            key: "leagues",
            kind: "multiSelect",
            label: "Leagues",
            options: [
              { value: "nfl", label: "NFL" },
              { value: "nba", label: "NBA" },
            ],
          },
          {
            key: "genres",
            kind: "multiSelect",
            label: "Genres",
          },
          {
            key: "teams",
            kind: "multiSelect",
            search: true,
            label: "Followed teams",
            placeholder: "Search teams…",
          },
        ],
      },
      {
        key: "tuning",
        label: "Advanced tuning",
        advanced: true,
        fields: [{ key: "endpoint", kind: "text", label: "Custom endpoint" }],
      },
    ],
  };

  let saved: Record<string, unknown> | null = null;
  apiFetch.mockImplementation(async (path: string, init?: RequestInit) => {
    if (path === "/plugins/sports/settings?locale=en") {
      return {
        settings: saved ?? {
          leagues: ["nfl", "legacy-cup"],
          genres: ["scifi"],
          teams: ["custom-team"],
          endpoint: "",
        },
        schema,
      };
    }
    if (path === "/plugins/sports/options/genres?locale=en") {
      return { options: [{ value: "scifi", label: "Sci-Fi" }] };
    }
    if (path === "/plugins/sports/options/teams?q=bos&locale=en") {
      return { options: [{ value: "nhl:bos", label: "Boston Bruins", hint: "NHL" }] };
    }
    if (path === "/plugins/sports/settings" && init?.method === "PUT") {
      saved = (JSON.parse(String(init.body)) as { settings: Record<string, unknown> }).settings;
      return { status: "saved" };
    }
    return { options: [] };
  });

  render(
    <PluginSetup
      detail={detail}
      onDetail={async () => {}}
      onChanged={() => {}}
      onError={() => {}}
    />,
  );

  // Static options multiSelect shows chips for known options and saved unknown values.
  const leaguesBtn = await screen.findByRole("button", { name: "Leagues" });
  expect(leaguesBtn).toHaveTextContent("NFL");
  expect(leaguesBtn).toHaveTextContent("legacy-cup");

  // Runtime /options/{key} multiSelect shows loaded option labels as chips.
  const genresBtn = screen.getByRole("button", { name: "Genres" });
  expect(genresBtn).toHaveTextContent("Sci-Fi");

  // Search-backed multiSelect does not eagerly call /options/teams on load.
  expect(apiFetch).not.toHaveBeenCalledWith(expect.stringContaining("/options/teams"));

  // Pick another static option in MultiSelectRow.
  fireEvent.click(leaguesBtn);
  fireEvent.click(await screen.findByRole("option", { name: "NBA" }));
  fireEvent.keyDown(document, { key: "Escape" });

  // Search multiSelect keeps saved values as removable chips, queries ?q=…, and adds/removes chips.
  expect(screen.getByText("custom-team")).toBeInTheDocument();
  fireEvent.change(screen.getByRole("textbox", { name: "Followed teams" }), {
    target: { value: "bos" },
  });
  await waitFor(() =>
    expect(apiFetch).toHaveBeenCalledWith(
      "/plugins/sports/options/teams?q=bos&locale=en",
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    ),
  );
  fireEvent.click(await screen.findByRole("option", { name: /Boston Bruins/ }));
  expect(screen.getByRole("button", { name: "Remove Boston Bruins" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Remove custom-team" }));
  expect(screen.queryByText("custom-team")).toBeNull();

  // Collapsible advanced group starts collapsed and opens on click.
  expect(screen.queryByLabelText("Custom endpoint")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Advanced tuning" }));
  expect(screen.getByLabelText("Custom endpoint")).toBeInTheDocument();

  // Saved payload preserves string lists for every multiSelect field.
  fireEvent.click(screen.getByRole("button", { name: "Save settings" }));
  await waitFor(() =>
    expect(saved).toEqual({
      leagues: ["nfl", "legacy-cup", "nba"],
      genres: ["scifi"],
      teams: ["nhl:bos"],
      endpoint: "",
    }),
  );
});

it("lists only enabled xtream/m3u IPTV sources in LiveTVSourceGrantsPicker and saves grants", async () => {
  let granted = false;
  apiFetch.mockImplementation(async (url: string) => {
    if (url === "/livetv/sources") {
      return [
        { id: "src-xt", name: "Infinity Xtream", kind: "", auth: { type: "xtream" }, disabled: false },
        { id: "src-m3u", name: "Backup M3U", kind: "", hasPlaylist: true, disabled: false },
        { id: "src-off", name: "Disabled IPTV", kind: "", auth: { type: "xtream" }, disabled: true },
        { id: "src-plex", name: "Plex Guide", kind: "plex", disabled: false },
        { id: "src-plug", name: "Plugin Feed", kind: "plugin:community.live-events/channels", disabled: false },
        { id: "src-guide", name: "XMLTV Only", kind: "guideOnly", hasPlaylist: false, disabled: false },
      ];
    }
    if (url === "/plugins/community.live-events/settings?locale=en") {
      return {
        settings: { selectedGroups: [] },
        schema: {
          groups: [
            {
              id: "groups",
              title: "Channel groups",
              fields: [
                { key: "selectedGroups", kind: "multiSelect", label: "Included groups" },
              ],
            },
          ],
        },
      };
    }
    if (url.startsWith("/plugins/community.live-events/options/selectedGroups")) {
      return {
        options: granted ? [{ value: "USA | Sports", label: "USA | Sports" }] : [],
      };
    }
    if (url === "/plugins/community.live-events/grants") {
      granted = true;
      return {};
    }
    return {};
  });
  const onChanged = vi.fn();
  render(
    <PluginSetup
      detail={{
        ...detail,
        id: "community.live-events",
        permissions: {
          ...detail.permissions,
          declared: { livetv: "read" },
          lines: ["Reads IPTV channels from sources you choose"],
          needsLiveTVSources: true,
          grants: { livetvSources: [] },
        },
      }}
      onDetail={async () => {}}
      onChanged={onChanged}
      onError={() => {}}
    />,
  );

  expect(await screen.findByText("Infinity Xtream")).toBeInTheDocument();
  expect(screen.getByText("Backup M3U")).toBeInTheDocument();
  expect(screen.queryByText("Disabled IPTV")).toBeNull();
  expect(screen.queryByText("Plex Guide")).toBeNull();
  expect(screen.queryByText("Plugin Feed")).toBeNull();
  expect(screen.queryByText("XMLTV Only")).toBeNull();

  // Wait for initial settings load so schema is populated before toggling grants.
  expect(await screen.findByText("Included groups")).toBeInTheDocument();
  expect(screen.queryByRole("switch", { name: "Include excluded groups for Infinity Xtream" })).toBeNull();
  apiFetch.mockClear();

  fireEvent.click(screen.getByRole("button", { name: "Infinity Xtream" }));
  await waitFor(() => expect(onChanged).toHaveBeenCalledOnce());
  expect(apiFetch).toHaveBeenCalledWith("/plugins/community.live-events/grants", {
    method: "PUT",
    body: JSON.stringify({ livetvSources: ["src-xt"] }),
  });
  expect(apiFetch).toHaveBeenCalledWith(
    "/plugins/community.live-events/options/selectedGroups?locale=en",
    expect.objectContaining({ method: "POST" }),
  );

  apiFetch.mockClear();
  fireEvent.click(screen.getByRole("switch", { name: "Allow adult channels" }));
  await waitFor(() =>
    expect(apiFetch).toHaveBeenCalledWith("/plugins/community.live-events/grants", {
      method: "PUT",
      body: JSON.stringify({ livetvSources: [], livetvIncludeAdult: true }),
    }),
  );
  expect(apiFetch).toHaveBeenCalledWith(
    "/plugins/community.live-events/options/selectedGroups?locale=en",
    expect.objectContaining({ method: "POST" }),
  );
});

it("toggles per-source excluded groups and clears them when source is removed", async () => {
  apiFetch.mockImplementation(async (path: string) => {
    if (path === "/livetv/sources") {
      return [
        { id: "src-xt", name: "Infinity Xtream", kind: "xtream" },
        { id: "src-m3u", name: "Backup M3U", kind: "m3u" },
      ];
    }
    if (path.startsWith("/plugins/community.live-events/settings")) {
      return {
        settings: { selectedGroups: [] },
        schema: {
          groups: [
            {
              id: "groups",
              title: "Channel groups",
              fields: [
                { key: "selectedGroups", kind: "multiSelect", label: "Included groups" },
              ],
            },
          ],
        },
      };
    }
    if (path.startsWith("/plugins/community.live-events/options/selectedGroups")) {
      return { options: [] };
    }
    return {};
  });
  const onChanged = vi.fn();
  const { rerender } = render(
    <PluginSetup
      detail={{
        ...detail,
        id: "community.live-events",
        permissions: {
          ...detail.permissions,
          declared: { livetv: "read" },
          lines: ["Reads IPTV channels from sources you choose"],
          needsLiveTVSources: true,
          grants: { livetvSources: ["src-xt"] },
        },
      }}
      onDetail={async () => {}}
      onChanged={onChanged}
      onError={() => {}}
    />,
  );

  const exclSwitch = await screen.findByRole("switch", {
    name: "Include excluded groups for Infinity Xtream",
  });
  expect(exclSwitch).not.toBeChecked();
  expect(
    screen.queryByRole("switch", { name: "Include excluded groups for Backup M3U" }),
  ).toBeNull();
  expect(await screen.findByText("Included groups")).toBeInTheDocument();
  apiFetch.mockClear();

  fireEvent.click(exclSwitch);
  await waitFor(() =>
    expect(apiFetch).toHaveBeenCalledWith("/plugins/community.live-events/grants", {
      method: "PUT",
      body: JSON.stringify({ livetvSources: ["src-xt"], livetvExcludedSources: ["src-xt"] }),
    }),
  );
  expect(apiFetch).toHaveBeenCalledWith(
    "/plugins/community.live-events/options/selectedGroups?locale=en",
    expect.objectContaining({ method: "POST" }),
  );

  rerender(
    <PluginSetup
      detail={{
        ...detail,
        id: "community.live-events",
        permissions: {
          ...detail.permissions,
          declared: { livetv: "read" },
          lines: ["Reads IPTV channels from sources you choose"],
          needsLiveTVSources: true,
          grants: { livetvSources: ["src-xt"], livetvExcludedSources: ["src-xt"] },
        },
      }}
      onDetail={async () => {}}
      onChanged={onChanged}
      onError={() => {}}
    />,
  );
  apiFetch.mockClear();
  fireEvent.click(screen.getByRole("button", { name: "Infinity Xtream" }));
  await waitFor(() =>
    expect(apiFetch).toHaveBeenCalledWith("/plugins/community.live-events/grants", {
      method: "PUT",
      body: JSON.stringify({ livetvSources: [], livetvExcludedSources: [] }),
    }),
  );
});
