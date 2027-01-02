import { fireEvent, render, screen, waitFor, within, cleanup } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { PosterAccounts } from "../pages/settings/PosterAccounts";
import { PosterProviders } from "../pages/metadata/PosterProviders";
import { api, ApiError, apiFetch } from "../lib/api";
vi.mock("../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/api")>()),
  api: { getConfig: vi.fn() },
  apiFetch: vi.fn(),
}));
afterEach(cleanup);
it("sets up RPDB and Custom from a fresh config before choosing either in Artwork", async () => {
  type StoredPosters = {
    order?: string[];
    accounts?: Record<string, { enabled?: boolean; apiKey?: string; urlTemplate?: string }>;
    [key: string]: unknown;
  };
  let stored: { posters?: StoredPosters } = {};
  vi.mocked(api.getConfig).mockImplementation(
    async () => stored as unknown as Awaited<ReturnType<typeof api.getConfig>>,
  );
  vi.mocked(apiFetch).mockImplementation(async (url, opts) => {
    if (url === "/discovery/overlays/poster-sources") {
      const accounts = stored.posters?.accounts;
      return {
        order: stored.posters?.order ?? ["owner", "tmdb"],
        sources: [
          {
            id: "owner",
            label: "Your posters",
            configured: true,
            setup: "/services/overview?search=PosterFlow",
          },
          {
            id: "tmdb",
            label: "TMDB",
            configured: true,
            setup: "/services/overview?search=TMDB",
          },
          {
            id: "rpdb",
            label: "RPDB",
            configured: Boolean(accounts?.rpdb?.enabled),
            setup: "/services/overview?search=RPDB",
          },
          {
            id: "custom",
            label: "Custom posters",
            configured: Boolean(accounts?.custom?.enabled),
            setup: "/services/overview?search=Custom%20posters",
          },
        ],
      } as never;
    }
    const value = JSON.parse(opts!.body as string) as StoredPosters;
    const merged: StoredPosters = { ...stored.posters, ...value };
    stored = { posters: merged };
    return { value: merged } as never;
  });
  const view = render(
    <MemoryRouter>
      <PosterAccounts locked={false}>
        {(cards, savedNote) => (
          <>
            {cards}
            {savedNote}
          </>
        )}
      </PosterAccounts>
    </MemoryRouter>,
  );
  const reloadNote =
    "Apps reload posters the next time they open a library; some may need to be restarted.";
  const rpdb = await screen.findByRole("switch", { name: "RPDB enabled" });
  await waitFor(() => expect(rpdb).toBeEnabled());
  expect(screen.queryByText(reloadNote)).not.toBeInTheDocument();
  fireEvent.click(rpdb);
  fireEvent.change(screen.getByLabelText("API key"), { target: { value: "rpdb-key" } });
  fireEvent.click(screen.getByRole("button", { name: "Save and enable" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  expect(screen.getByText(reloadNote)).toBeInTheDocument();
  fireEvent.click(screen.getByRole("switch", { name: "Custom posters enabled" }));
  fireEvent.change(screen.getByLabelText("Poster URL template"), {
    target: { value: "https://example.com/{type}/{tmdb_id}" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save and enable" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  view.unmount();
  render(
    <MemoryRouter>
      <PosterProviders onSaved={() => {}} />
    </MemoryRouter>,
  );
  const group = await screen.findByRole("group", { name: "Poster source" });
  expect(screen.queryByText(reloadNote)).not.toBeInTheDocument();
  expect(within(group).queryByRole("link", { name: "Set up" })).not.toBeInTheDocument();
  expect(within(group).getAllByRole("checkbox")).toHaveLength(4);
  expect(within(group).getByRole("checkbox", { name: "Your posters" })).toBeChecked();
  expect(within(group).getByRole("checkbox", { name: "TMDB" })).toBeChecked();
  expect(within(group).getByRole("checkbox", { name: "RPDB" })).not.toBeChecked();
  expect(within(group).getByRole("checkbox", { name: "Custom posters" })).not.toBeChecked();

  fireEvent.click(within(group).getByRole("checkbox", { name: "RPDB" }));
  await waitFor(() => {
    expect(within(group).getByRole("checkbox", { name: "RPDB" })).toBeChecked();
    expect(within(group).getByRole("checkbox", { name: "RPDB" })).toBeEnabled();
  });
  expect(apiFetch).toHaveBeenCalledWith("/config/posters", {
    method: "PUT",
    body: JSON.stringify({ order: ["owner", "tmdb", "rpdb"] }),
  });
  expect(stored.posters?.order).toEqual(["owner", "tmdb", "rpdb"]);
  expect(screen.getByText(reloadNote)).toBeInTheDocument();

  fireEvent.click(within(group).getByRole("checkbox", { name: "Custom posters" }));
  await waitFor(() => {
    expect(within(group).getByRole("checkbox", { name: "Custom posters" })).toBeChecked();
    expect(within(group).getByRole("checkbox", { name: "Custom posters" })).toBeEnabled();
  });
  expect(apiFetch).toHaveBeenCalledWith("/config/posters", {
    method: "PUT",
    body: JSON.stringify({ order: ["owner", "tmdb", "rpdb", "custom"] }),
  });
  expect(stored.posters?.order).toEqual(["owner", "tmdb", "rpdb", "custom"]);
  expect(screen.queryByLabelText("API key")).not.toBeInTheDocument();
});

it("opens the setup drawer from a disabled provider's Set up button", async () => {
  vi.mocked(api.getConfig).mockResolvedValue(
    {} as unknown as Awaited<ReturnType<typeof api.getConfig>>,
  );
  render(
    <MemoryRouter>
      <PosterAccounts locked={false}>{(cards) => <>{cards}</>}</PosterAccounts>
    </MemoryRouter>,
  );
  const setUp = await screen.findByRole("button", { name: /Set up RPDB/ });
  await waitFor(() => expect(setUp).toBeEnabled());
  // No dead link to a tab that doesn't exist yet.
  expect(screen.queryByRole("link", { name: /Set up RPDB/ })).not.toBeInTheDocument();
  fireEvent.click(setUp);
  expect(await screen.findByRole("dialog")).toBeInTheDocument();
  expect(screen.getByLabelText("API key")).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Save and enable" })).toBeInTheDocument();
});

it("leaves an enabled provider's tab without throwing", async () => {
  vi.mocked(api.getConfig).mockResolvedValue({
    posters: {
      version: 1,
      source: "tmdb",
      accounts: { postersplus: { enabled: true, baseUrl: "https://posters.example" } },
    },
  } as unknown as Awaited<ReturnType<typeof api.getConfig>>);
  const page = (tab: string) => (
    <MemoryRouter>
      <PosterAccounts locked={false} tab={tab}>
        {(cards) => <>{cards}</>}
      </PosterAccounts>
    </MemoryRouter>
  );
  const view = render(page("postersplus"));
  expect(await screen.findByLabelText("Server URL")).toBeInTheDocument();
  view.rerender(page("overview"));
  await waitFor(() => expect(screen.queryByLabelText("Server URL")).not.toBeInTheDocument());
  expect(screen.getByRole("switch", { name: "PostersPlus enabled" })).toBeInTheDocument();
});

// After any first save the server sends every provider, the ones never set up with empty
// fields. In 0.4.0 to 0.4.2 that saved "on" with nothing in it, and the server refused.
it.each([
  ["PostersPlus", "postersplus", "Server URL", "baseUrl", "is required for this service"],
  ["XRDB", "xrdb", "Server URL", "baseUrl", "is required for this service"],
  ["RPDB", "rpdb", "API key", "apiKey", "An API key is required."],
  [
    "Custom posters",
    "custom",
    "Poster URL template",
    "urlTemplate",
    "is required for this service",
  ],
])(
  "opens the setup of %s once other posters were saved",
  async (name, id, label, field, message) => {
    const empty = { enabled: false, baseUrl: "", apiKey: "", urlTemplate: "", profile: "" };
    const accounts = {
      postersplus: empty,
      xrdb: empty,
      betterposters: { ...empty, enabled: true },
      rpdb: empty,
      custom: empty,
    };
    const posters = { ...empty, accounts, version: 1, generation: 1, source: "tmdb" };
    vi.mocked(api.getConfig).mockResolvedValue({ posters } as unknown as Awaited<
      ReturnType<typeof api.getConfig>
    >);
    vi.mocked(apiFetch).mockReset();
    vi.mocked(apiFetch).mockRejectedValue(
      new ApiError(400, "invalid_config", "configuration is invalid", [
        { field: `posters.accounts.${id}.${field}`, message },
      ]),
    );
    render(
      <MemoryRouter>
        <PosterAccounts locked={false}>{(cards) => <>{cards}</>}</PosterAccounts>
      </MemoryRouter>,
    );
    for (const role of ["switch", "button"]) {
      const control = await screen.findByRole(role, {
        name: role === "switch" ? `${name} enabled` : new RegExp(`Set up ${name}`),
      });
      await waitFor(() => expect(control).toBeEnabled());
      fireEvent.click(control);
      const dialog = await screen.findByRole("dialog");
      expect(within(dialog).getByLabelText(label)).toHaveValue("");
      expect(apiFetch).toHaveBeenCalledTimes(role === "switch" ? 0 : 1);
      expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();
      if (role === "button") break;

      // Saved with nothing in it, the reason stands at the field.
      fireEvent.click(within(dialog).getByRole("button", { name: "Save and enable" }));
      expect(await within(dialog).findByRole("alert")).toHaveTextContent(
        id === "rpdb" ? "An API key is required." : "This service requires an address.",
      );
      fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
      await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    }
  },
);

it("hides the keys of a pasted PostersPlus link before it is saved", async () => {
  vi.mocked(apiFetch).mockClear();
  vi.mocked(api.getConfig).mockResolvedValue(
    {} as unknown as Awaited<ReturnType<typeof api.getConfig>>,
  );
  render(
    <MemoryRouter>
      <PosterAccounts locked={false}>{(cards) => <>{cards}</>}</PosterAccounts>
    </MemoryRouter>,
  );
  const setUp = await screen.findByRole("button", { name: /Set up PostersPlus/ });
  await waitFor(() => expect(setUp).toBeEnabled());
  fireEvent.click(setUp);
  const url = await screen.findByLabelText("Server URL");
  fireEvent.input(url, {
    target: {
      value:
        "https://posters.example/poster?tmdb_id={tmdb_id?}&vpcb=e0b84f&tmdb_key=hidden-tmdb&access_key=hidden%26access",
    },
    inputType: "insertFromPaste",
  });
  expect(url).toHaveValue("https://posters.example/poster?tmdb_id={tmdb_id?}&vpcb=e0b84f");
  expect(screen.getByLabelText("API key")).toHaveAttribute("type", "password");
  expect(screen.getByLabelText("API key")).toHaveValue("hidden&access");
  fireEvent.click(screen.getByRole("button", { name: "Save and enable" }));
  await waitFor(() => expect(apiFetch).toHaveBeenCalled());
  const [, sent] = vi.mocked(apiFetch).mock.calls[0]!;
  expect(JSON.parse(sent!.body as string).accounts.postersplus).toMatchObject({
    apiKey: "hidden&access",
    urlTemplate: "tmdb_key=hidden-tmdb",
  });
});
