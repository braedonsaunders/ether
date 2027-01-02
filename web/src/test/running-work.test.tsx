import { act, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PlexServers } from "../pages/settings/PlexServers";
import { ViewerImports } from "../pages/viewers/ViewerImports";

// Work that Ether does behind a page must show on it, also after a reload.

const json = (body: unknown) =>
  new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });

type Route = (path: string, method: string) => unknown;

function backend(route: Route) {
  const calls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const path = String(input).replace(/^\/ether/, "");
      const method = init?.method ?? "GET";
      calls.push(`${method} ${path}`);
      return json(route(path, method) ?? {});
    }),
  );
  return calls;
}

const tick = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

const plan = {
  id: "p1",
  imported: false,
  items: [{ title: "A remembered film", key: 1, views: 1, rating: 0, offsetMs: 0 }],
  lists: [],
  warnings: [],
};

describe("running work", () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("goes on showing an import after a reload until it is done", async () => {
    let done = false;
    backend((path) => {
      if (path.endsWith("jobs?viewer=12&source=plex"))
        return { import: { id: "p1", status: "running", done: 0, total: 0, plan } };
      if (path.endsWith("/migration/import/p1"))
        return done
          ? { id: "p1", status: "done", done: 10, total: 10, plan: { ...plan, imported: true } }
          : { id: "p1", status: "running", done: 3, total: 10 };
      if (path.endsWith("/plex-servers")) return [];
      return {};
    });
    render(<ViewerImports viewer={12} username="Alex" />);

    expect(await screen.findByText("Importing…")).toBeInTheDocument();
    await tick(1000);
    expect(screen.getByText("Importing… 3 of 10 titles")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Import reviewed records" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Preview import" })).toBeDisabled();

    done = true;
    await tick(1000);
    expect(screen.getByRole("button", { name: "Import complete" })).toBeInTheDocument();
    expect(screen.queryByText(/Importing…/)).toBeNull();
  });

  it("starts one import and says when it fails", async () => {
    let failed = false;
    const calls = backend((path, method) => {
      if (path.endsWith("jobs?viewer=12&source=plex"))
        return { preview: { id: "v1", status: "done", plan } };
      if (path.endsWith("/migration/import") && method === "POST")
        return { id: "p1", status: "running", done: 0, total: 0, plan };
      if (path.endsWith("/migration/import/p1"))
        return { id: "p1", status: failed ? "error" : "running", done: 0, total: 0 };
      if (path.endsWith("/plex-servers")) return [];
      return {};
    });
    render(<ViewerImports viewer={12} username="Alex" />);

    const button = await screen.findByRole("button", { name: "Import reviewed records" });
    fireEvent.click(button);
    expect(await screen.findByText("Importing…")).toBeInTheDocument();
    fireEvent.click(button);
    expect(calls.filter((c) => c === "POST /api/adoption/migration/import")).toHaveLength(1);

    failed = true;
    await tick(1000);
    expect(screen.getByRole("alert")).toHaveTextContent("The import didn't finish. Try again.");
    expect(button).toBeEnabled();
  });

  it("follows a library check until it is done", async () => {
    let state = "checking";
    backend((path) => {
      if (path === "/api/plex-servers")
        return [
          {
            id: 1,
            name: "Living room",
            url: "http://192.168.1.10:32400",
            stepAside: true,
            stepAsideStatus: {
              state,
              checked: state === "checking" ? 1200 : undefined,
              movies: 7,
              showsFull: 0,
              showsPartial: 0,
              episodes: 0,
              unmatched: 0,
              lastScan: state === "checking" ? 0 : 1700000000,
              problem: "",
            },
            problem: "",
            viewers: [],
          },
        ];
      if (path === "/api/plex-servers/1/accounts") return [];
      if (path === "/api/viewers") return [];
      return {};
    });
    render(
      <MemoryRouter>
        <PlexServers enabled />
      </MemoryRouter>,
    );

    expect(
      await screen.findByText(/Checking this server's library… 1,200 items checked/),
    ).toBeInTheDocument();
    // A large library takes several passes; the page stays with it between them.
    state = "matching";
    await tick(3000);
    expect(screen.getByText(/Still matching titles…/)).toBeInTheDocument();
    state = "complete";
    await tick(3000);
    expect(screen.getByText(/Up to date · 7 movies/)).toBeInTheDocument();
  });
});
