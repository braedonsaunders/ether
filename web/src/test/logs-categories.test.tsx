import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, useLocation } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { LogEntry } from "../lib/types";
import Logs from "../pages/Logs";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const CATEGORIES = [
  "server",
  "playback",
  "sources",
  "apps",
  "library",
  "livetv",
  "plugins",
  "accounts",
  "notifications",
  "other",
];

const ENTRIES: LogEntry[] = [
  {
    id: 1,
    time: "2026-12-10T09:00:00Z",
    level: "ERROR",
    category: "server",
    message: "failed to open database",
  },
  {
    id: 2,
    time: "2026-12-10T09:01:00Z",
    level: "DEBUG",
    category: "playback",
    message: "in-progress pin skipped: pin share of cache budget full",
    attrs: { component: "playback", bytes: "669509521" },
  },
  {
    id: 3,
    time: "2026-12-10T09:02:00Z",
    level: "ERROR",
    category: "playback",
    message: "release failed to open",
    attrs: { component: "playback", session: "s1" },
  },
  {
    id: 4,
    time: "2026-12-10T09:03:00Z",
    level: "WARN",
    category: "playback",
    message: "segment late",
    attrs: { component: "transcode" },
  },
  {
    id: 5,
    time: "2026-12-10T09:04:00Z",
    level: "ERROR",
    category: "sources",
    message: "indexer search failed",
    attrs: { component: "newznab" },
  },
];

const RANK: Record<string, number> = { debug: 0, info: 1, warn: 2, error: 3 };

// A stand-in for GET /api/logs that filters and counts like the server.
function serveLogs(url: URL) {
  const level = url.searchParams.get("level") ?? "";
  const q = (url.searchParams.get("q") ?? "").toLowerCase();
  const cats = (url.searchParams.get("category") ?? "").split(",").filter(Boolean);
  const comps = (url.searchParams.get("component") ?? "").split(",").filter(Boolean);
  const match = (e: LogEntry, skipCategory: boolean, skipComponent: boolean) =>
    (!level || RANK[e.level.toLowerCase()]! >= RANK[level]!) &&
    (!q || e.message.toLowerCase().includes(q)) &&
    (skipCategory || !cats.length || cats.includes(e.category!)) &&
    (skipComponent || !comps.length || comps.includes(e.attrs?.component ?? ""));
  const components = new Map<string, number>();
  for (const e of ENTRIES)
    if (e.attrs?.component && match(e, false, true))
      components.set(e.attrs.component, (components.get(e.attrs.component) ?? 0) + 1);
  return {
    entries: ENTRIES.filter((e) => match(e, false, false)),
    total: ENTRIES.length,
    categories: CATEGORIES.map((category) => ({
      category,
      count: ENTRIES.filter((e) => e.category === category && match(e, true, false)).length,
    })),
    components: [...components].map(([component, count]) => ({ component, count })),
  };
}

function stubLogs() {
  const urls: URL[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL) => {
      const url = new URL(String(input), "http://ether.test");
      if (url.pathname.endsWith("/logs")) urls.push(url);
      return new Response(JSON.stringify(serveLogs(url)), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
  return urls;
}

function Search() {
  return <output data-testid="search">{useLocation().search}</output>;
}

function renderLogs(path = "/maintenance/logs") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Logs />
      <Search />
    </MemoryRouter>,
  );
}

function shownMessages() {
  return [...document.querySelectorAll("[data-log-entry]")].map(
    (row) => row.querySelector("span.basis-full")?.textContent,
  );
}

function chip(name: RegExp) {
  return within(screen.getByRole("group", { name: "Log categories" })).getByRole("button", {
    name,
  });
}

describe("Logs categories", () => {
  it("shows category chips with counts and a category label on each line", async () => {
    stubLogs();
    renderLogs();
    await screen.findByText("failed to open database");
    expect(chip(/^All/)).toHaveTextContent("All5");
    expect(chip(/^All/)).toHaveAttribute("aria-pressed", "true");
    expect(chip(/^Server/)).toHaveTextContent("Server1");
    expect(chip(/^Playback/)).toHaveTextContent("Playback3");
    expect(chip(/^Sources/)).toHaveTextContent("Sources1");
    // Empty buckets stay out of the way.
    expect(
      within(screen.getByRole("group", { name: "Log categories" })).queryByRole("button", {
        name: /^Live TV/,
      }),
    ).toBeNull();
    // "Playback · in-progress pin skipped…", the owner's example record.
    expect(shownMessages()).toContain(
      "Playback · in-progress pin skipped: pin share of cache budget full",
    );
    expect(shownMessages()).toContain("Server · failed to open database");
  });

  it("filters by category, combines with level and text, and keeps it in the URL", async () => {
    const urls = stubLogs();
    renderLogs();
    await screen.findByText("failed to open database");

    fireEvent.click(chip(/^Playback/));
    await waitFor(() => expect(screen.queryByText("failed to open database")).toBeNull());
    expect(urls.at(-1)!.searchParams.get("category")).toBe("playback");
    expect(screen.getByTestId("search")).toHaveTextContent("?category=playback");
    expect(chip(/^Playback/)).toHaveAttribute("aria-pressed", "true");
    expect(shownMessages()).toHaveLength(3);

    // Errors + Playback: what went wrong in playback.
    fireEvent.click(screen.getByRole("radio", { name: "Errors" }));
    await waitFor(() => expect(shownMessages()).toEqual(["Playback · release failed to open"]));
    expect(urls.at(-1)!.searchParams.get("level")).toBe("error");
    expect(urls.at(-1)!.searchParams.get("category")).toBe("playback");
    // Counts follow the level filter, not the category one.
    expect(chip(/^Server/)).toHaveTextContent("Server1");
    expect(chip(/^Playback/)).toHaveTextContent("Playback1");

    // Several categories at once, then text on top.
    fireEvent.click(chip(/^Server/));
    await waitFor(() => expect(shownMessages()).toHaveLength(2));
    expect(screen.getByTestId("search").textContent).toContain("category=server%2Cplayback");
    fireEvent.change(screen.getByRole("searchbox", { name: "Filter logs" }), {
      target: { value: "database" },
    });
    await waitFor(() => expect(shownMessages()).toEqual(["Server · failed to open database"]));
    expect(urls.at(-1)!.searchParams.get("q")).toBe("database");

    // All clears the category filter but keeps the level.
    fireEvent.click(chip(/^All/));
    await waitFor(() => expect(screen.getByTestId("search").textContent).toBe("?level=error"));
  });

  it("restores the filter from the URL after a reload", async () => {
    const urls = stubLogs();
    renderLogs("/maintenance/logs?category=playback&level=error");
    expect(await screen.findByText("release failed to open")).toBeInTheDocument();
    expect(screen.queryByText("failed to open database")).toBeNull();
    expect(urls[0]!.searchParams.get("category")).toBe("playback");
    expect(urls[0]!.searchParams.get("level")).toBe("error");
    expect(chip(/^Playback/)).toHaveAttribute("aria-pressed", "true");
    expect(screen.getByRole("radio", { name: "Errors" })).toHaveAttribute("aria-checked", "true");
  });

  it("filters by exact component with counts", async () => {
    const urls = stubLogs();
    renderLogs();
    await screen.findByText("failed to open database");

    fireEvent.click(screen.getByRole("button", { name: "Component" }));
    const option = await screen.findByRole("option", { name: /^playback/ });
    expect(option).toHaveTextContent("playback2");
    expect(screen.getByRole("option", { name: /^transcode/ })).toHaveTextContent("transcode1");
    fireEvent.click(option);

    await waitFor(() =>
      expect(shownMessages()).toEqual([
        "Playback · release failed to open",
        "Playback · in-progress pin skipped: pin share of cache budget full",
      ]),
    );
    expect(urls.at(-1)!.searchParams.get("component")).toBe("playback");
    expect(screen.getByTestId("search")).toHaveTextContent("?component=playback");
    // Category counts apply the component filter.
    expect(chip(/^Playback/)).toHaveTextContent("Playback2");
    expect(
      within(screen.getByRole("group", { name: "Log categories" })).queryByRole("button", {
        name: /^Server/,
      }),
    ).toBeNull();
  });

  it("restores a component filter from the URL", async () => {
    const urls = stubLogs();
    renderLogs("/maintenance/logs?component=transcode");
    expect(await screen.findByText("segment late")).toBeInTheDocument();
    expect(shownMessages()).toEqual(["Playback · segment late"]);
    expect(urls[0]!.searchParams.get("component")).toBe("transcode");
  });
});
