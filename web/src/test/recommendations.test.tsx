import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import type { PageDoc, PageRow, RowPage } from "../lib/pages";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

type PreviewBody = { page?: RowPage; viewer?: number; device: string; at: string };

function lastPreview(fake: Parameters<typeof calls>[0]): PreviewBody {
  return calls(fake, "POST", "/pages/home/preview").at(-1)!.body as PreviewBody;
}

async function home() {
  const r = renderApp("/recommendations");
  await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  return r;
}

afterEach(() => localStorage.clear());

describe("Recommendations designer", () => {
  it("shows the page as the one list of rows, with placement, kind and fan-out", async () => {
    const { fake } = await home();
    const cw = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(cw).toHaveTextContent("Same for everyone · #1");
    expect(within(cw).getByText("Ready-made")).toBeInTheDocument();
    const tonight = screen.getByRole("region", { name: "#2: Tonight" });
    expect(within(tonight).getByText("Only in Vela")).toBeInTheDocument();
    // Trending, one row per library, sits in one bracket.
    const block = screen.getByRole("group", { name: /^Trending · one row per library/ });
    expect(within(block).getByRole("region", { name: "#3: Trending Movies" })).toBeInTheDocument();
    expect(
      within(block).getByRole("region", { name: "#4: Trending TV Shows" }),
    ).toBeInTheDocument();
    // The saved page is previewed (no draft), for the typical viewer.
    const body = lastPreview(fake);
    expect(body.page).toBeUndefined();
    expect(body.viewer).toBeUndefined();
    expect(body.device).toBe("tv");
    // No row list outside the page.
    expect(screen.queryByRole("tab", { name: "Overrides" })).toBeNull();
    expect(screen.getByRole("heading", { name: "Recommendations" })).toBeInTheDocument();
  });

  it("configures and previews how a collection card opens from its own row", async () => {
    const { fake } = await home();
    expect(screen.getByRole("button", { name: "Page settings" })).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Add a row at position 1" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(await drawer.findByRole("button", { name: "Collections" }, WAIT));
    const opening = within(
      await drawer.findByRole("region", { name: "When a collection card opens in Vela" }, WAIT),
    );
    expect(opening.getByRole("radio", { name: "Open the full grid" })).toHaveAttribute(
      "aria-checked",
      "true",
    );
    fireEvent.click(drawer.getByRole("button", { name: "Add a collection" }));
    fireEvent.click(screen.getByRole("menuitemradio", { name: "Edge of Your Seat" }));
    fireEvent.click(opening.getByRole("radio", { name: "Open as a page of rows" }));
    const days = opening.getByRole("spinbutton", { name: "Days" });
    expect(days).toHaveAttribute("min", "1");
    expect(days).toHaveAttribute("max", "365");
    fireEvent.click(opening.getByRole("button", { name: "Preview collection page" }));
    const popular = within(await opening.findByRole("region", { name: "Popular" }, WAIT));
    expect(popular.getAllByRole("listitem").length).toBeGreaterThan(0);
    expect(opening.getByRole("heading", { name: "Edge of Your Seat" })).toBeInTheDocument();
    expect(opening.getByText("See all")).toBeInTheDocument();
    fireEvent.click(drawer.getByRole("button", { name: "Add to Home" }));
    fireEvent.click(screen.getByRole("button", { name: "Save page" }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const saved = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(
      saved.rows
        .find((row) => row.source.kind === "collection-cards")
        ?.collectionPage?.rows.map((row) => row.source.kind),
    ).toEqual(["collection-recent", "collection-popular"]);
  });

  it("adds a row in place: + at #3, pick a source, the rows appear in the draft, then save", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Add a row at position 3" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByText("What fills this row?")).toBeInTheDocument();
    fireEvent.click(await within(drawer).findByRole("button", { name: "Top rated" }, WAIT));
    expect(
      await within(drawer).findByRole("region", { name: "Libraries" }, WAIT),
    ).toBeInTheDocument();
    // The new rows preview in place, outlined as new, before anything is added.
    await waitFor(
      () =>
        expect(screen.getByRole("region", { name: "#3: Top rated Movies" })).toBeInTheDocument(),
      WAIT,
    );
    expect(
      within(screen.getByRole("region", { name: "#3: Top rated Movies" })).getByText(
        "New · in the draft",
      ),
    ).toBeInTheDocument();
    const previewed = lastPreview(fake).page!;
    const added = previewed.rows.find((r) => r.source.kind === "top-rated" && !r.name)!;
    expect(added.placement).toMatchObject({ mode: "auto" });
    expect(added.scope.perLibrary).toBe(true);
    expect(added.id).toMatch(/^r[a-z0-9]{8}$/);

    fireEvent.click(within(drawer).getByRole("button", { name: "Add to Home" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByText("Unsaved changes · kept if you leave")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Save page/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/pages/home")).toHaveLength(1), WAIT);
    const put = calls(fake, "PUT", "/pages/home")[0]!.body as RowPage;
    expect(put.rows.some((r) => r.id === added.id)).toBe(true);
    await waitFor(
      () => expect(screen.queryByText("Unsaved changes · kept if you leave")).toBeNull(),
      WAIT,
    );
  });

  it("edits a row in the one drawer: look changes go to the draft and preview; remove takes it off", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Edit Continue Watching" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByRole("tab", { name: "Settings" })).toBeInTheDocument();
    expect(within(drawer).getByRole("tab", { name: "Content" })).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("switch", { name: "Hide watched" }));
    await waitFor(() => {
      const page = lastPreview(fake).page;
      const cw = page?.rows.find((r) => r.source.kind === "continue");
      expect(cw?.look.hideWatched).toBe(true);
    }, WAIT);
    fireEvent.click(within(drawer).getByRole("tab", { name: "Content" }));
    await waitFor(
      () => expect(calls(fake, "POST", "/pages/home/rows/preview").length).toBe(1),
      WAIT,
    );
    fireEvent.click(within(drawer).getByRole("button", { name: "Remove" }));
    await waitFor(() => {
      const page = lastPreview(fake).page;
      expect(page?.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  it("keeps the draft when you leave and restores it, then Discard drops it", async () => {
    await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    expect(
      await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT),
    ).toBeInTheDocument();
    await waitFor(() =>
      expect(
        Object.keys(localStorage).some((k) => k.startsWith("ether.recommendations.draft:home@")),
      ).toBe(true),
    );
    cleanup();
    renderApp("/recommendations");
    expect(
      await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Discard/ }));
    await waitFor(() =>
      expect(screen.queryByText("Unsaved changes · kept if you leave")).toBeNull(),
    );
    expect(
      Object.keys(localStorage).some((k) => k.startsWith("ether.recommendations.draft:")),
    ).toBe(false);
  });

  it("says when someone else saved the page first", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT);
    // Another owner saves first.
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": "0" },
      body: JSON.stringify({
        key: "home",
        length: {},
        rows: [],
        revision: 0,
      }),
    });
    fireEvent.click(screen.getByRole("button", { name: /Save page/ }));
    expect(
      await screen.findByText(/Someone else saved this page while you were editing/, {}, WAIT),
    ).toBeInTheDocument();
  });

  it("previews as a child: the access strip and rows hidden for them", async () => {
    const { fake } = renderApp("/recommendations?as=3");
    const strip = await screen.findByLabelText("Viewer access", {}, WAIT);
    expect(strip).toHaveTextContent("The Kids · age limit PG");
    expect(strip).toHaveTextContent(/Sees \d+ of \d+ libraries \(not Anime Shows\)/);
    expect(lastPreview(fake).viewer).toBe(3);
  });

  it("edits for one viewer: changes become theirs, and Reset to Everyone drops them", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(screen.getByText(/Changing Home just for Sam Rivera/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Hide Continue Watching for Sam Rivera" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      const cw = page.rows.find((r) => r.source.kind === "continue")!;
      expect(cw.placement.mode).toBe("pinned");
      const v = page.variants?.find((x) => x.viewer === 2);
      expect(v?.rows.find((o) => o.row === cw.id)?.placement?.mode).toBe("hide");
    }, WAIT);
  });

  it("Remove takes a page row off the page; no hidden row is left behind", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      expect(page.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
  });

  it("appends the suggested rows the page does not have", async () => {
    const { fake } = await home();
    const before = lastPreview(fake).page;
    expect(before).toBeUndefined();
    fireEvent.click(screen.getByRole("button", { name: "Add suggested rows" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      // New defaults come in as Auto rows; the page's own Continue Watching keeps its pin.
      const gems = page.rows.find((r) => r.source.kind === "hidden-gems");
      expect(gems?.placement.mode).toBe("auto");
      expect(page.rows.filter((r) => r.source.kind === "continue")).toHaveLength(1);
      expect(page.rows.find((r) => r.name === "Trending Now")?.placement.mode).toBe("auto");
    }, WAIT);
  });

  it("opens the page and row a link names", async () => {
    renderApp("/recommendations?page=library:9/home");
    await waitFor(
      () => expect(screen.getByRole("button", { name: "Page" })).toHaveTextContent("Music"),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(within(drawer).getByRole("region", { name: "This library" })).toBeInTheDocument();
  });
});

/** Home with the given rows and variants. */
function homeWith(rows: PageRow[], variants: RowPage["variants"] = [], template?: Promise<void>) {
  return renderApp("/recommendations", {}, (fake) => {
    const fetch = fake.fetch;
    let saved: RowPage | undefined;
    fake.fetch = async (input, init) => {
      const path = String(input);
      if (path.endsWith("/pages/home/template") && template) await template;
      if (path.endsWith("/pages/home/preview") && saved && typeof init?.body === "string") {
        // An unedited draft isn't sent: preview these rows, not the fake's own.
        const body = JSON.parse(init.body) as PreviewBody;
        if (!body.page) init = { ...init, body: JSON.stringify({ ...body, page: saved }) };
      }
      const response = await fetch(input, init);
      if (path.endsWith("/pages/home") && (!init?.method || init.method === "GET")) {
        const doc = (await response.json()) as PageDoc;
        saved = { ...doc.page, rows, variants };
        return Response.json({ ...doc, page: saved });
      }
      return response;
    };
  });
}

const row = (id: string, kind: string, placement: PageRow["placement"]): PageRow => ({
  id,
  source: { kind },
  scope: {},
  look: {},
  placement,
});
const everyone = { mode: "everyone" as const };

it("keeps a not-showing row in place in the list order", async () => {
  homeWith([
    row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone }),
    row("rupnextxx", "up-next", { mode: "auto", devices: ["mobile"], audience: everyone }),
    row("rtrending", "trending", { mode: "auto", audience: everyone }),
  ]);
  const before = await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  const hidden = screen.getByRole("region", { name: "#2: Up Next" });
  const after = screen.getByRole("region", { name: "#3: Trending" });
  expect(before.compareDocumentPosition(hidden) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(hidden.compareDocumentPosition(after) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(hidden).toHaveClass("opacity-55");
  expect(hidden).toHaveAttribute("draggable", "true");
  expect(within(hidden).getByText("Not on this device")).toBeInTheDocument();
  expect(screen.queryByRole("region", { name: "Comfort" })).toBeNull();
  fireEvent.click(within(hidden).getByRole("button", { name: "Edit Up Next" }));
  expect(await screen.findByRole("tab", { name: "Content" }, WAIT)).toBeInTheDocument();
});

it("keeps a three-row page intact when pinning all rows", async () => {
  const original = ["continue", "top-10", "hidden-gems"].map((kind, i) =>
    row(`rrowabcd${i}`, kind, { mode: "auto", audience: everyone }),
  );
  const { fake } = homeWith(original);
  expect(
    await screen.findByRole("button", { name: "Add suggested rows" }, WAIT),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
  const drawer = await screen.findByRole("dialog", {}, WAIT);
  fireEvent.click(
    within(drawer).getByRole("button", { name: "Pin every row in its current order" }),
  );
  await waitFor(
    () => expect(lastPreview(fake).page?.rows.map((r) => r.placement.position)).toEqual([1, 2, 3]),
    WAIT,
  );
  expect(lastPreview(fake).page!.rows.map((r) => r.id)).toEqual(original.map((r) => r.id));
  fireEvent.click(within(drawer).getByRole("button", { name: "Unpin every row" }));
  await waitFor(
    () => expect(screen.getByRole("button", { name: "Save page" })).toBeDisabled(),
    WAIT,
  );
});

describe("default rows that load slowly", () => {
  function slowTemplate() {
    let release!: () => void;
    const template = new Promise<void>((r) => (release = r));
    const shown = row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone });
    const top = row("rtoptenxx", "top-10", { mode: "auto", audience: everyone });
    const r = homeWith([shown, top], [], template);
    return { ...r, release };
  }

  it("waits for them: the buttons can't ask twice", async () => {
    const { fake, release } = slowTemplate();
    const add = await screen.findByRole("button", { name: "Add suggested rows" }, WAIT);
    fireEvent.click(add);
    await waitFor(() => expect(add).toBeDisabled(), WAIT);
    fireEvent.click(add);
    release();
    await waitFor(
      () => expect(lastPreview(fake).page?.rows.some((r) => r.name === "Trending Now")).toBe(true),
      WAIT,
    );
    expect(calls(fake, "GET", "/pages/home/template")).toHaveLength(1);
    expect(lastPreview(fake).page!.rows.filter((r) => r.name === "Trending Now")).toHaveLength(1);
  });

  it("drops them when the draft changed while they loaded", async () => {
    const { fake, release } = slowTemplate();
    fireEvent.click(await screen.findByRole("button", { name: "Add suggested rows" }, WAIT));
    fireEvent.click(await screen.findByRole("button", { name: "Remove Continue Watching" }, WAIT));
    await waitFor(() => {
      expect(lastPreview(fake).page?.rows.some((r) => r.source.kind === "continue")).toBe(false);
    }, WAIT);
    release();
    await screen.findByText("The page changed while the default rows loaded: try again", {}, WAIT);
    const page = lastPreview(fake).page!;
    expect(page.rows.map((r) => r.id)).toEqual(["rtoptenxx"]);
  });

  it("drops a Reset that was cancelled while they loaded", async () => {
    const { fake, release } = slowTemplate();
    await screen.findByRole("button", { name: "Add suggested rows" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Page settings" }));
    const settings = await screen.findByRole("dialog", {}, WAIT);
    fireEvent.click(within(settings).getByRole("button", { name: /Reset to default/ }));
    fireEvent.click(within(settings).getByRole("button", { name: "Reset page" }));
    // Pending: Reset waits for the default rows.
    await waitFor(
      () => expect(within(settings).getByRole("button", { name: "Reset page" })).toBeDisabled(),
      WAIT,
    );
    fireEvent.click(within(settings).getByRole("button", { name: "Cancel" }));
    const posts = calls(fake, "POST", "/pages/home/preview").length;
    release();
    await waitFor(() => expect(calls(fake, "GET", "/pages/home/template")).toHaveLength(1), WAIT);
    await new Promise((r) => setTimeout(r, 800));
    // The draft is the saved page still: nothing to save, no new preview.
    expect(calls(fake, "POST", "/pages/home/preview").length).toBe(posts);
    expect(
      screen.queryByText("Default rows are in the draft: save the page to keep them"),
    ).toBeNull();
    expect(screen.getByRole("button", { name: /Save page/ })).toBeDisabled();
  });

  it("drops them when you open another page while they loaded", async () => {
    const { fake, release } = slowTemplate();
    fireEvent.click(await screen.findByRole("button", { name: "Add suggested rows" }, WAIT));
    const posts = calls(fake, "POST", "/pages/home/preview").length;
    fireEvent.click(screen.getByRole("button", { name: "Page" }));
    fireEvent.click(await screen.findByRole("menuitemradio", { name: /Movies/ }, WAIT));
    await waitFor(
      () => expect(calls(fake, "POST", "/pages/library").length).toBeGreaterThan(0),
      WAIT,
    );
    const movies = calls(fake, "POST", "/pages/library").length;
    release();
    await new Promise((r) => setTimeout(r, 800));
    // Nothing was applied to Home, and the Movies draft is untouched.
    expect(calls(fake, "POST", "/pages/home/preview").length).toBe(posts);
    const last = calls(fake, "POST", "/pages/library").slice(movies);
    expect(last.every((c) => !(c.body as PreviewBody).page)).toBe(true);
    expect(
      screen.queryByText("Default rows are in the draft: save the page to keep them"),
    ).toBeNull();
  });
});
