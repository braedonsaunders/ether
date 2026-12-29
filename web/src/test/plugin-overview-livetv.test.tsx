import { render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { InstalledPluginDrawer } from "../pages/plugins/InstalledPluginDrawer";
import type { PluginDetail } from "../pages/plugins/types";

function makeLiveTVPluginDetail(): PluginDetail {
  return {
    id: "community.example.tv",
    name: "Example Live TV",
    version: "1.0.0",
    kind: "livetv_source",
    summary: "Provides live TV channels.",
    enabled: true,
    verified: true,
    shadow: false,
    autoUpdate: true,
    health: "ok",
    capabilities: ["livetv_channels"],
    roles: [{ role: "livetv_channels", on: true }],
    installedAt: 1_762_000_000,
    manifest: {
      id: "community.example.tv",
      version: "1.0.0",
      name: "Example Live TV",
      ether: {
        protocol: 1,
        kind: "livetv_source",
        capabilities: ["livetv_channels"],
        runtime: { kind: "hosted", entry: "plugin.js" },
        contributes: {},
      },
    },
    permissions: {
      lines: ["Provides Live TV channels"],
      declared: {},
      grants: {},
      needsViewers: false,
      needsFolders: false,
    },
    healthDetail: {
      status: "ok",
      restarts: 0,
      slow: 0,
      drops: 0,
      egressBytes: 0,
    },
    privacy: { declaredHosts: [], observedHosts: {} },
    impact: {
      calls: 2,
      errors: 0,
      p50Ms: 20,
      p95Ms: 40,
      egressBytes: 0,
      kvBytes: 0,
      slow: 0,
      eventDrops: 0,
      restarts: 0,
    },
  };
}

function jsonResp(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("PluginOverview Live TV guide strip", () => {
  it("requests POST /livetv/guide with until and enabled channel IDs and renders programmes", async () => {
    const now = Date.now();
    const guideCalls: Array<{ url: string; method: string }> = [];
    const detail = makeLiveTVPluginDetail();

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      const method = (init?.method ?? "GET").toUpperCase();

      if (url.includes("/extend/registry")) return jsonResp({ version: 1, descriptors: [] });
      if (url.includes("/collections")) return jsonResp({ collections: [] });
      if (url.includes("/livetv/sources")) {
        return jsonResp([
          {
            id: "src-1",
            name: "Example Live TV",
            kind: `plugin:${detail.id}/channels`,
            channelCount: 2,
          },
        ]);
      }
      if (url.includes("/livetv/channels")) {
        return jsonResp([
          { id: "ch-1", sourceId: "src-1", name: "Sports One", number: "10", enabled: true },
          { id: "ch-off", sourceId: "src-1", name: "Disabled", number: "11", enabled: false },
          { id: "ch-other", sourceId: "other-src", name: "Other", number: "12", enabled: true },
        ]);
      }
      if (url.includes("/livetv/guide")) {
        guideCalls.push({ url, method });
        if (method !== "POST") return jsonResp({ error: "method not allowed" }, 405);
        return jsonResp([
          {
            channelId: "ch-1",
            start: new Date(now - 15 * 60_000).toISOString(),
            end: new Date(now + 45 * 60_000).toISOString(),
            item: { title: "Championship Match" },
          },
          {
            channelId: "ch-1",
            start: new Date(now + 45 * 60_000).toISOString(),
            end: new Date(now + 105 * 60_000).toISOString(),
            item: { title: "Postgame Show" },
          },
        ]);
      }
      if (url.includes(`/plugins/${detail.id}/calls`)) return jsonResp({ calls: [] });
      if (url.includes(`/plugins/${detail.id}/journal`)) return jsonResp({ entries: [] });
      if (url.includes(`/plugins/${detail.id}/jobs`)) return jsonResp([]);
      if (url.includes(`/plugins/${detail.id}/actions`)) return jsonResp({ actions: [], jobs: [] });
      if (url.includes(`/plugins/${detail.id}/setup`))
        return jsonResp({ pluginId: detail.id, steps: [] });
      if (url.includes(`/plugins/${detail.id}`)) return jsonResp(detail);
      return jsonResp({});
    });

    render(
      <MemoryRouter>
        <InstalledPluginDrawer
          pluginId={detail.id}
          onClose={() => {}}
          onChanged={() => {}}
          onRemoved={() => {}}
        />
      </MemoryRouter>,
    );

    await waitFor(() => {
      expect(screen.getByText("Championship Match")).toBeInTheDocument();
    });
    expect(screen.getByText(/Postgame Show/)).toBeInTheDocument();
    expect(
      screen.queryByText("No programme guide for the next few hours."),
    ).not.toBeInTheDocument();

    expect(guideCalls).toHaveLength(1);
    const call = guideCalls[0]!;
    expect(call.method).toBe("POST");
    const parsed = new URL(call.url, "http://localhost");
    expect(parsed.searchParams.get("from")).toBeTruthy();
    expect(parsed.searchParams.get("until")).toBeTruthy();
    expect(parsed.searchParams.get("to")).toBeNull();
    expect(parsed.searchParams.get("channels")).toBe("ch-1");
  });

  it("skips /livetv/guide when the plugin source has no enabled channels", async () => {
    const guideCalls: string[] = [];
    const detail = makeLiveTVPluginDetail();

    vi.spyOn(globalThis, "fetch").mockImplementation(async (input) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (url.includes("/extend/registry")) return jsonResp({ version: 1, descriptors: [] });
      if (url.includes("/collections")) return jsonResp({ collections: [] });
      if (url.includes("/livetv/sources")) {
        return jsonResp([
          {
            id: "src-1",
            name: "Example Live TV",
            kind: `plugin:${detail.id}/channels`,
            channelCount: 0,
          },
        ]);
      }
      if (url.includes("/livetv/channels")) {
        return jsonResp([
          { id: "ch-off", sourceId: "src-1", name: "Disabled", number: "11", enabled: false },
        ]);
      }
      if (url.includes("/livetv/guide")) {
        guideCalls.push(url);
        return jsonResp([]);
      }
      if (url.includes(`/plugins/${detail.id}/calls`)) return jsonResp({ calls: [] });
      if (url.includes(`/plugins/${detail.id}/journal`)) return jsonResp({ entries: [] });
      if (url.includes(`/plugins/${detail.id}/jobs`)) return jsonResp([]);
      if (url.includes(`/plugins/${detail.id}/actions`)) return jsonResp({ actions: [], jobs: [] });
      if (url.includes(`/plugins/${detail.id}/setup`))
        return jsonResp({ pluginId: detail.id, steps: [] });
      if (url.includes(`/plugins/${detail.id}`)) return jsonResp(detail);
      return jsonResp({});
    });

    render(
      <MemoryRouter>
        <InstalledPluginDrawer
          pluginId={detail.id}
          onClose={() => {}}
          onChanged={() => {}}
          onRemoved={() => {}}
        />
      </MemoryRouter>,
    );

    await waitFor(() => {
      expect(screen.getByText("No programme guide for the next few hours.")).toBeInTheDocument();
    });
    expect(guideCalls).toHaveLength(0);
  });
});
