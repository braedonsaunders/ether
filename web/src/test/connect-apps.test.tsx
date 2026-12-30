import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ConnectApps } from "../pages/me/ConnectApps";

afterEach(() => vi.restoreAllMocks());

async function openAndCreate(appLabel: string) {
  fireEvent.click(await screen.findByRole("button", { name: appLabel }));
  const dialog = await screen.findByRole("dialog", { name: appLabel });
  fireEvent.click(within(dialog).getByRole("button", { name: "Create connection" }));
}

it("mints a viewer-scoped secret once and can reveal its QR code", async () => {
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    const body =
      init?.method === "POST"
        ? {
            surface: "stremio",
            url: "https://ether.example/stremio/secret/manifest.json",
            qr: "data:image/png;base64,AA==",
          }
        : { apps: ["stremio"] };
    return new Response(JSON.stringify(body), { status: 200 });
  });
  render(<ConnectApps base="/me" token="portal" />);
  await openAndCreate("Stremio");
  expect(
    await screen.findByDisplayValue("https://ether.example/stremio/secret/manifest.json"),
  ).toBeInTheDocument();
  expect(screen.getByText("This secret is shown only once.")).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Open in Stremio" })).toHaveAttribute(
    "href",
    "stremio://ether.example/stremio/secret/manifest.json",
  );
  expect(screen.getByAltText("QR code for the server address")).toHaveAttribute(
    "src",
    "data:image/png;base64,AA==",
  );
  expect(fetchMock).toHaveBeenLastCalledWith(
    "/ether/api/me/apps/stremio",
    expect.objectContaining({
      method: "POST",
      headers: expect.objectContaining({ Authorization: "Bearer portal", "X-Ether-Request": "1" }),
    }),
  );
});

it("lists enabled plugin frontend adapters and shows their address and token", async () => {
  const fetchMock = vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    const body =
      init?.method === "POST"
        ? {
            surface: "plugin:acme.reader:opds",
            url: "https://ether.example/opds",
            token: "ethg_plugin_secret",
            qr: "data:image/png;base64,AA==",
          }
        : {
            apps: ["plugin:acme.reader:opds"],
            adapters: {
              "plugin:acme.reader:opds": { name: "Reader OPDS", auth: "ether_token" },
            },
          };
    return new Response(JSON.stringify(body), { status: 200 });
  });
  render(<ConnectApps base="/me" token="portal" />);
  await openAndCreate("Reader OPDS");
  expect(await screen.findByDisplayValue("https://ether.example/opds")).toBeInTheDocument();
  expect(screen.getByLabelText("Token")).toHaveValue("ethg_plugin_secret");
  expect(fetchMock).toHaveBeenLastCalledWith(
    "/ether/api/me/apps/plugin%3Aacme.reader%3Aopds",
    expect.objectContaining({
      method: "POST",
      headers: expect.objectContaining({ Authorization: "Bearer portal", "X-Ether-Request": "1" }),
    }),
  );
});

it("explains how to enable HTTPS when Stremio has no secure address", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) =>
    init?.method === "POST"
      ? new Response(JSON.stringify({ error: { code: "stremio_https_required" } }), { status: 503 })
      : new Response(JSON.stringify({ apps: ["stremio"] }), { status: 200 }),
  );
  render(<ConnectApps base="/me" token="portal" />);
  await openAndCreate("Stremio");
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Stremio needs HTTPS. Ask the server owner to give this server a secure (HTTPS) address, then try again.",
  );
});

it("explains what to configure when no server address is available", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) =>
    init?.method === "POST"
      ? new Response(JSON.stringify({ error: { code: "address_unavailable" } }), { status: 503 })
      : new Response(JSON.stringify({ apps: ["jellyfin"] }), { status: 200 }),
  );
  render(<ConnectApps base="/me" token="portal" />);
  await openAndCreate("Jellyfin");
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Server address unavailable. Ask the server owner to set a reachable server address, then try again.",
  );
});

it("does not show a previous viewer's secret after changing profiles", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(
    async (_url, init) =>
      new Response(
        JSON.stringify(
          init?.method === "POST"
            ? {
                surface: "stremio",
                url: "https://ether.example/stremio/old-secret/manifest.json",
                qr: "data:image/png;base64,AA==",
              }
            : { apps: ["stremio"] },
        ),
        { status: 200 },
      ),
  );
  const view = render(<ConnectApps base="/viewers/1" token="owner" />);
  await openAndCreate("Stremio");
  expect(
    await screen.findByDisplayValue("https://ether.example/stremio/old-secret/manifest.json"),
  ).toBeInTheDocument();
  view.rerender(<ConnectApps base="/viewers/2" token="owner" />);
  await screen.findByRole("button", { name: "Stremio" });
  expect(
    screen.queryByDisplayValue("https://ether.example/stremio/old-secret/manifest.json"),
  ).not.toBeInTheDocument();
});

it("does not show a mint that finishes after changing profiles", async () => {
  let finish: ((response: Response) => void) | undefined;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) =>
    init?.method === "POST"
      ? new Promise<Response>((resolve) => {
          finish = resolve;
        })
      : new Response(JSON.stringify({ apps: ["stremio"] }), { status: 200 }),
  );
  const view = render(<ConnectApps base="/viewers/1" token="owner" />);
  await openAndCreate("Stremio");
  view.rerender(<ConnectApps base="/viewers/2" token="owner" />);
  await screen.findByRole("button", { name: "Stremio" });
  await act(async () => {
    finish?.(
      new Response(
        JSON.stringify({
          surface: "stremio",
          url: "https://ether.example/old-secret",
          qr: "data:image/png;base64,AA==",
        }),
        { status: 200 },
      ),
    );
  });
  expect(screen.queryByText("https://ether.example/old-secret")).not.toBeInTheDocument();
});

it("shows only enabled apps and opens Plex or Create connection from their drawer", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(
    async () => new Response(JSON.stringify({ apps: ["plex", "jellyfin"] }), { status: 200 }),
  );
  render(<ConnectApps base="/me" token="portal" />);
  const plexRow = await screen.findByRole("button", { name: "Plex" });
  expect(screen.getByRole("button", { name: "Jellyfin" })).toBeInTheDocument();
  expect(screen.queryByText("Emby")).not.toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Create connection" })).not.toBeInTheDocument();
  expect(screen.queryByRole("link", { name: "Open Plex" })).not.toBeInTheDocument();
  fireEvent.click(plexRow);
  const plexDialog = await screen.findByRole("dialog", { name: "Plex" });
  expect(within(plexDialog).getByRole("link", { name: "Open Plex" })).toHaveAttribute(
    "href",
    "https://app.plex.tv",
  );
  fireEvent.click(within(plexDialog).getByRole("button", { name: "Close" }));
  fireEvent.click(screen.getByRole("button", { name: "Jellyfin" }));
  const jellyfinDialog = await screen.findByRole("dialog", { name: "Jellyfin" });
  expect(within(jellyfinDialog).getByRole("button", { name: "Create connection" })).toBeVisible();
});

const everyApp = ["plex", "jellyfin", "emby", "silo", "stremio", "webdav", "m3u", "xtream"];
const appNames = (container: HTMLElement) =>
  within(container)
    .getAllByRole("listitem")
    .flatMap((row) =>
      [...within(row).queryAllByRole("button"), ...within(row).queryAllByRole("link")].map((el) =>
        el.getAttribute("aria-label"),
      ),
    );

it("offers Vela first while the server serves it and opens it signed in", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    if (!String(url).includes("/me/web-player"))
      return new Response(JSON.stringify({ apps: everyApp }));
    expect((init?.headers as Record<string, string>).Authorization).toBe("Bearer portal");
    const code = init?.method === "POST" ? "#code=once" : "";
    return new Response(
      JSON.stringify({
        available: true,
        players: [{ id: "vela", url: `https://ether.example/vela/${code}` }],
      }),
    );
  });
  const replace = vi.fn();
  const tab = { opener: window, location: { replace } } as unknown as Window;
  vi.spyOn(window, "open").mockReturnValue(tab);
  const { container } = render(<ConnectApps base="/me" token="portal" />);
  const vela = await screen.findByRole("link", { name: "Open Vela" });
  expect(vela).toHaveAttribute("href", "https://ether.example/vela/");
  expect(appNames(container)).toEqual([
    "Open Vela",
    "Plex",
    "Jellyfin",
    "Emby",
    "Silo",
    "Stremio",
    "WebDAV",
    "M3U",
    "IPTV apps (Xtream)",
  ]);
  fireEvent.click(vela);
  await waitFor(() =>
    expect(replace).toHaveBeenCalledWith("https://ether.example/vela/#code=once"),
  );
  expect(tab.opener).toBeNull();
});

it("does not offer Vela when the server has none", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(
    async (url) =>
      new Response(
        JSON.stringify(
          String(url).includes("/web-player")
            ? { available: true, players: [{ id: "jellyfin", url: "/jellyfin/web/ether-signin" }] }
            : { apps: ["jellyfin"] },
        ),
      ),
  );
  render(<ConnectApps base="/me" token="portal" />);
  expect(await screen.findByRole("button", { name: "Jellyfin" })).toBeInTheDocument();
  expect(screen.queryByText("Vela")).not.toBeInTheDocument();
});

it("keeps the owner's list for a viewer as it was", async () => {
  const fetchMock = vi
    .spyOn(globalThis, "fetch")
    .mockImplementation(async () => new Response(JSON.stringify({ apps: everyApp })));
  const { container } = render(<ConnectApps base="/viewers/2" token="owner" manageLogins />);
  await screen.findByRole("button", { name: "Plex" });
  expect(appNames(container)).toEqual([
    "Plex",
    "Jellyfin",
    "Emby",
    "Silo",
    "Stremio",
    "WebDAV",
    "M3U",
  ]);
  expect(fetchMock.mock.calls.some(([url]) => String(url).includes("web-player"))).toBe(false);
});

it("speaks of the viewer's own password only to the viewer, and only for apps that take it", async () => {
  const own = /^Use your own username and password/;
  const keeps = /Your own password keeps working\.$/;
  for (const [app, label, props, says] of [
    ["jellyfin", "Jellyfin", { base: "/me" }, true],
    ["emby", "Emby", { base: "/me" }, true],
    ["jellyfin", "Jellyfin", { base: "/viewers/7", manageLogins: true }, false],
    ["silo", "Silo", { base: "/me" }, false],
  ] as const) {
    vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
      const body =
        init?.method === "POST"
          ? { surface: app, url: "https://ether.example", username: "a", password: "p", qr: "" }
          : { apps: [app] };
      return new Response(JSON.stringify(body), { status: 200 });
    });
    const page = render(<ConnectApps token="portal" {...props} />);
    await screen.findByRole("button", { name: label });
    expect(screen.queryAllByText(own)).toHaveLength(says ? 1 : 0);
    await openAndCreate(label);
    expect(await screen.findByText("This secret is shown only once.")).toBeInTheDocument();
    expect(screen.queryAllByText(keeps)).toHaveLength(says ? 1 : 0);
    page.unmount();
  }
});

it("does not speak of a password for a connection without one", async () => {
  vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
    const body =
      init?.method === "POST"
        ? { surface: "jellyfin", url: "https://ether.example", token: "secret", qr: "" }
        : { apps: ["jellyfin"] };
    return new Response(JSON.stringify(body), { status: 200 });
  });
  render(<ConnectApps base="/me" token="portal" />);
  await openAndCreate("Jellyfin");
  expect(await screen.findByText("This secret is shown only once.")).toBeInTheDocument();
  expect(screen.queryByText(/Your own password keeps working/)).not.toBeInTheDocument();
});
