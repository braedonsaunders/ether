import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { HeartWatchlist } from "../pages/me/HeartWatchlist";
import { PortalTrakt } from "../pages/me/PortalTrakt";

afterEach(() => vi.unstubAllGlobals());

const WAIT = { timeout: 4000 };

it("turns the heart-is-watchlist choice on, off by default", async () => {
  const save = vi.fn(async () => ({}));
  render(<HeartWatchlist load={async () => ({ enabled: false })} save={save} />);
  const toggle = await screen.findByRole("switch", { name: "My heart is my watchlist" });
  // The card is named after where it applies; the name of the choice stands once, on its row.
  expect(screen.getByText("Heart in Jellyfin and Emby")).toBeInTheDocument();
  expect(screen.getAllByText("My heart is my watchlist")).toHaveLength(1);
  await waitFor(() => expect(toggle).not.toBeDisabled());
  expect(toggle).not.toBeChecked();
  fireEvent.click(toggle);
  await waitFor(() => expect(toggle).toBeChecked());
  expect(save).toHaveBeenCalledWith(true);
});

it("lets an owner set a viewer's heart on the Watchlist tab", async () => {
  const { renderApp } = await import("./harness");
  const { fake } = renderApp("/viewers/2/lists");
  // The owner reads the console: the line is not "my" there.
  const toggle = await screen.findByRole("switch", { name: "The heart is the watchlist" }, WAIT);
  expect(screen.queryByText("My heart is my watchlist")).toBeNull();
  expect(
    await screen.findByRole("switch", { name: "Show favourites as a playlist in Plex." }, WAIT),
  ).toBeInTheDocument();
  await waitFor(() => expect(toggle).not.toBeDisabled());
  fireEvent.click(toggle);
  await waitFor(() => expect(toggle).toBeChecked());
  expect(
    fake.state.calls.some(
      (call) =>
        call.method === "POST" &&
        call.path === "/viewers/2/heart-watchlist" &&
        (call.body as { enabled: boolean }).enabled === true,
    ),
  ).toBe(true);
  expect(screen.queryByText("Trakt watchlist sync")).toBeNull();
  expect(screen.queryByText(/Trakt watchlist is full/)).toBeNull();
});

it("says plainly on the Watchlist tab when the viewer's Trakt watchlist is full", async () => {
  const { renderApp } = await import("./harness");
  renderApp("/viewers/2/lists", {}, (fake) => fake.state.traktWatchlistFull.add(2));
  expect(
    await screen.findByText(
      "Sam Rivera's Trakt watchlist is full. Changes are kept in Ether.",
      {},
      WAIT,
    ),
  ).toBeInTheDocument();
});

function stubPortalTrakt(status: Record<string, unknown>) {
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => new Response(JSON.stringify(status))),
  );
}

it("tells the viewer on /me, under Trakt, that their Trakt watchlist is full", async () => {
  stubPortalTrakt({ configured: true, connected: true, username: "sam", watchlistFull: true });
  render(<PortalTrakt token="viewer-grant" />);
  expect(
    await screen.findByText("Your Trakt watchlist is full. Changes are kept in Ether."),
  ).toBeInTheDocument();
});

it("says nothing under Trakt on /me while the list is not full", async () => {
  stubPortalTrakt({ configured: true, connected: true, username: "sam" });
  render(<PortalTrakt token="viewer-grant" />);
  expect(await screen.findByText("Connected as sam")).toBeInTheDocument();
  expect(screen.queryByText(/Trakt watchlist is full/)).toBeNull();
});
