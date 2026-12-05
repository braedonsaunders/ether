import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import {
  FEATURED_BANNER,
  loadDraft,
  peekDraft,
  type PageDoc,
  type PageRow,
  type RowPage,
} from "../lib/pages";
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

afterEach(() => {
  localStorage.clear();
  sessionStorage.clear();
});

describe("Recommendations designer", () => {
  it("shows the page as the one list of rows, with placement, kind and fan-out", async () => {
    const { fake } = await home();
    const cw = screen.getByRole("region", { name: "#1: Continue Watching" });
    expect(cw).toHaveTextContent("Fixed at #1");
    expect(within(cw).getByText("Built in")).toBeInTheDocument();
    const tonight = screen.getByRole("region", { name: "#2: Tonight" });
    expect(within(tonight).getByText("Only in Vela")).toBeInTheDocument();
    // Both library shelves share the same slot of the pinned row.
    const block = screen.getByRole("group", { name: /^Trending · one row per library/ });
    expect(within(block).getByRole("region", { name: "#4: Trending Movies" })).toHaveTextContent(
      "Fixed at #4",
    );
    expect(
      within(block).getByRole("region", { name: "#4: Trending TV Shows" }),
    ).toBeInTheDocument();
    // The saved page is previewed (no draft), for the first viewer with history.
    const body = lastPreview(fake);
    expect(body.page).toBeUndefined();
    expect(body.viewer).toBe(1);
    expect(body.device).toBe("tv");
    // No row list outside the page.
    expect(screen.queryByRole("tab", { name: "Overrides" })).toBeNull();
    expect(screen.getByRole("heading", { name: "Recommendations" })).toBeInTheDocument();
  });

  it("remembers Typical viewer on the page after leaving", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Typical viewer" }));
    await waitFor(() => expect(lastPreview(fake).viewer).toBeUndefined(), WAIT);
    cleanup();
    const next = await home();
    expect(lastPreview(next.fake).viewer).toBeUndefined();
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
    const days = await opening.findByRole("spinbutton", { name: "Days" }, WAIT);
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
    expect(
      within(drawer).getByRole("button", { name: "Move the existing row here" }),
    ).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Add another copy" }));
    // The new rows preview in place, outlined as new, before anything is added.
    await waitFor(
      () => expect(screen.getByRole("region", { name: "#3: Top rated" })).toBeInTheDocument(),
      WAIT,
    );
    expect(
      within(screen.getByRole("region", { name: "#3: Top rated" })).getByText("New · in the draft"),
    ).toBeInTheDocument();
    const added = await waitFor(() => {
      const row = lastPreview(fake).page?.rows.find(
        (r) => r.source.kind === "top-rated" && !r.name,
      );
      expect(row).toBeDefined();
      return row!;
    }, WAIT);
    expect(added.placement).toMatchObject({ mode: "pinned", position: 3 });
    expect(added.scope.perLibrary).toBeFalsy();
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

  it("uses the next free fixed slot and moves only when the typed position is committed", async () => {
    await home();
    const banner = screen.getByRole("region", { name: "Featured banner" });
    const shelf = screen.getByRole("region", { name: "Edge of Your Seat" });
    expect(banner.compareDocumentPosition(shelf) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    fireEvent.click(within(shelf).getByRole("button", { name: "Edit Edge of Your Seat" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(drawer.getByRole("radio", { name: "Fixed spot" }));
    const position = drawer.getByRole("spinbutton", { name: "Position" });
    expect(position).toHaveValue("5");
    const before = peekDraft("home")!.rows;
    fireEvent.change(position, { target: { value: "2" } });
    expect(peekDraft("home")!.rows).toEqual(before);
    fireEvent.blur(position);
    const after = peekDraft("home")!.rows;
    expect(before[0]?.source.kind).toBe(FEATURED_BANNER);
    expect(after[0]).toEqual(before[0]);
    const shelves = before.filter((row) => row.source.kind !== FEATURED_BANNER);
    const moved = shelves.find((row) => row.source.kind === "collection")!;
    expect(after[2]).toMatchObject({ id: moved.id, placement: { mode: "pinned", position: 2 } });
    const orderAndMode = (rows: PageRow[]) =>
      rows.filter((row) => row.id !== moved.id).map((row) => [row.id, row.placement.mode]);
    expect(orderAndMode(after)).toEqual(orderAndMode(before));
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
    await waitFor(() => {
      const content = calls(fake, "POST", "/pages/home/rows/preview").at(-1)?.body as PreviewBody;
      expect(content).toMatchObject({ viewer: 1, device: "tv", at: lastPreview(fake).at });
      expect(
        content.page?.rows.find((row) => row.source.kind === "continue")?.look.hideWatched,
      ).toBe(true);
    }, WAIT);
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
    await waitFor(() => expect(peekDraft("home")).not.toBeNull(), WAIT);
    cleanup();
    renderApp("/recommendations");
    expect(
      await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Discard/ }));
    const confirm = within(
      await screen.findByRole("dialog", { name: "Discard page changes?" }, WAIT),
    );
    expect(confirm.getByText(/unsaved changes?\./)).toBeInTheDocument();
    fireEvent.click(confirm.getByRole("button", { name: "Discard" }));
    await waitFor(() =>
      expect(screen.queryByText("Unsaved changes · kept if you leave")).toBeNull(),
    );
    expect(peekDraft("home")).toBeNull();
  });

  it("says when someone else saved the page first", async () => {
    const { fake } = await home();
    fireEvent.click(screen.getByRole("button", { name: "Remove Continue Watching" }));
    await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT);
    // Another owner edits the same row first.
    const savedBefore = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": "0" },
      body: JSON.stringify({
        ...savedBefore.page,
        rows: savedBefore.page.rows.map((row) =>
          row.source.kind === "continue" ? { ...row, name: "Their change" } : row,
        ),
      }),
    });
    fireEvent.click(screen.getByRole("button", { name: /Save page/ }));
    expect(
      await screen.findByText(/Someone else saved this page while you were editing/, {}, WAIT),
    ).toBeInTheDocument();
  });

  it("reapplies a viewer hide after an unrelated shared save", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    const hide = await screen.findByRole(
      "button",
      { name: "Hide Continue Watching for Sam Rivera" },
      WAIT,
    );
    fireEvent.click(hide);
    const current = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    await fake.fetch("/ether/api/pages/home", {
      method: "PUT",
      headers: { "If-Match": String(current.page.revision) },
      body: JSON.stringify({ ...current.page, length: { rows: 12 } }),
    });
    fireEvent.click(screen.getByRole("button", { name: "Save page" }));
    await waitFor(() => expect(peekDraft("home")).toBeNull(), WAIT);
    const latest = (await fake
      .fetch("/ether/api/pages/home")
      .then((response) => response.json())) as PageDoc;
    expect(latest.page.length.rows).toBe(12);
    const row = latest.page.rows.find((row) => row.source.kind === "continue")!;
    expect(latest.page.variants?.find((variant) => variant.viewer === 2)?.rows).toContainEqual(
      expect.objectContaining({
        row: row.id,
        placement: expect.objectContaining({ mode: "hide" }),
      }),
    );
  });

  it("saves the child preset and turns off suggested rows together", async () => {
    const { fake } = renderApp("/recommendations?editing=3");
    fireEvent.click(
      await screen.findByRole("button", { name: "Set up The Kids as a child" }, WAIT),
    );
    const setup = await screen.findByRole("dialog", { name: "Set up The Kids as a child" }, WAIT);
    const save = within(setup).getByRole("button", { name: "Save" });
    await waitFor(() => expect(save).toBeEnabled(), WAIT);
    fireEvent.click(save);
    await waitFor(() => expect(setup).not.toBeInTheDocument(), WAIT);
    expect(screen.getByRole("switch", { name: "Let Ether add rows" })).not.toBeChecked();
    expect(calls(fake, "PUT", "/safety/policies/3")).toHaveLength(1);
  });

  it("previews as a child: the access strip and rows hidden for them", async () => {
    const { fake } = renderApp("/recommendations?as=3");
    const strip = await screen.findByLabelText("Viewer access", {}, WAIT);
    expect(strip).toHaveTextContent("The Kids · age limit PG");
    expect(strip).toHaveTextContent(/Sees \d+ of \d+ libraries \(not Anime Shows\)/);
    expect(lastPreview(fake).viewer).toBe(3);
    fireEvent.click(screen.getByRole("button", { name: "Edit Continue Watching" }));
    const drawer = within(await screen.findByRole("dialog", {}, WAIT));
    fireEvent.click(drawer.getByRole("radio", { name: "Only…" }));
    await waitFor(() => {
      const row = lastPreview(fake).page?.rows.find((row) => row.source.kind === "continue");
      expect(row?.placement.audience).toEqual({
        mode: "only",
        viewers: [3],
      });
    }, WAIT);
    fireEvent.click(drawer.getByRole("button", { name: "The Kids" }));
    expect(drawer.getByText("Choose at least one viewer for this row.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Save page" })).toBeDisabled();
  });

  it("edits for one viewer: changes become theirs, and Reset to Everyone drops them", async () => {
    const { fake } = renderApp("/recommendations?editing=2");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    expect(screen.getByText(/Changing Home just for Sam Rivera/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Set Parental controls →" })).toHaveAttribute(
      "href",
      "/viewers/2/limits",
    );
    expect(
      within(screen.getByRole("region", { name: "#2: Tonight" })).getByText("Hidden when empty"),
    ).toBeInTheDocument();
    expect(screen.getByText("What Sam Rivera sees").closest("details")).not.toHaveTextContent(
      "Tonight",
    );
    fireEvent.click(screen.getByRole("button", { name: "Hide Continue Watching for Sam Rivera" }));
    await waitFor(() => {
      const page = lastPreview(fake).page!;
      const cw = page.rows.find((r) => r.source.kind === "continue")!;
      expect(cw.placement.mode).toBe("pinned");
      const v = page.variants?.find((x) => x.viewer === 2);
      expect(v?.rows.find((o) => o.row === cw.id)?.placement?.mode).toBe("hide");
    }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Show Continue Watching again" }));
    expect(peekDraft("home")).toBeNull();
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
  const hidden = screen.getByRole("region", { name: "Up Next" });
  const after = screen.getByRole("region", { name: "Trending" });
  expect(before.compareDocumentPosition(hidden) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(hidden.compareDocumentPosition(after) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(hidden).toHaveClass("opacity-55");
  expect(hidden).toHaveAttribute("draggable", "true");
  expect(within(hidden).getByText("Not on this device")).toBeInTheDocument();
  expect(screen.queryByRole("region", { name: "Comfort" })).toBeNull();
  fireEvent.click(within(hidden).getByRole("button", { name: "Edit Up Next" }));
  expect(await screen.findByRole("tab", { name: "Content" }, WAIT)).toBeInTheDocument();
});

it("does not save a phantom draft when the server returns the banner after the shelves", async () => {
  homeWith([
    row("rcontinue", "continue", { mode: "pinned", position: 1, audience: everyone }),
    row("rbannerxx", FEATURED_BANNER, { mode: "auto", audience: everyone }),
  ]);
  await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
  expect(screen.getByRole("button", { name: "Save page" })).toBeDisabled();
  expect(screen.queryByText("Unsaved changes · kept if you leave")).toBeNull();
  expect(peekDraft("home")).toBeNull();
});

it("keeps a viewer and a picked slot when adding from Collections", async () => {
  renderApp("/recommendations?add=collection:c1&editing=3&fromPage=home&position=2");
  const audience = await screen.findByRole("button", { name: "Who sees this row?" }, WAIT);
  expect(audience).toHaveTextContent("Just for The Kids");
  fireEvent.click(await screen.findByRole("button", { name: "Home" }, WAIT));
  const drawer = await screen.findByRole("dialog", {}, WAIT);
  expect(within(drawer).getByRole("spinbutton", { name: "Position" })).toHaveValue("2");
  await waitFor(() => expect(peekDraft("home")).not.toBeNull(), WAIT);
  const draft = peekDraft("home")!;
  const added = draft.rows.find(
    (entry) =>
      entry.source.params?.collection === "c1" &&
      entry.placement.audience.viewers?.includes(3) &&
      draft.variants
        ?.find((variant) => variant.viewer === 3)
        ?.rows.some((override) => override.row === entry.id && override.placement?.position === 2),
  );
  expect(added).toBeDefined();
  expect(draft.rows.find((entry) => entry.source.kind === "continue")?.placement.position).toBe(1);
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

  it("adds a linked collection directly into the target page draft and filters Your collections by Movies / TV", async () => {
    const added = renderApp("/recommendations?page=library%3A1%2Frecommended&add=collection%3Ac1");
    const editDrawer = await screen.findByRole("dialog", {}, WAIT);
    expect(
      await screen.findByText("Unsaved changes · kept if you leave", {}, WAIT),
    ).toBeInTheDocument();
    // Closing the drawer keeps the newly added collection row in the draft.
    fireEvent.click(within(editDrawer).getAllByRole("button", { name: "Close" })[0]!);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    expect(screen.getByText("Unsaved changes · kept if you leave")).toBeInTheDocument();
    expect(
      loadDraft("library:1/recommended", 0)?.rows.some(
        (r) => r.source.kind === "collection" && r.source.params?.collection === "c1",
      ),
    ).toBe(true);
    added.unmount();

    renderApp("/recommendations?page=home");
    await screen.findByRole("region", { name: "#1: Continue Watching" }, WAIT);
    fireEvent.click(screen.getByRole("button", { name: "Add a row at position 1" }));
    const picker = await screen.findByRole("dialog", {}, WAIT);
    const collectionsGroup = await within(picker).findByRole(
      "group",
      { name: "Your collections" },
      WAIT,
    );
    const filter = within(collectionsGroup).getByRole("radiogroup", {
      name: "Filter collections by media type",
    });
    expect(
      within(collectionsGroup).getByRole("button", { name: "Edge of Your Seat" }),
    ).toBeInTheDocument();
    fireEvent.click(within(filter).getByRole("radio", { name: "TV shows" }));
    expect(
      within(collectionsGroup).queryByRole("button", { name: "Edge of Your Seat" }),
    ).toBeNull();
    fireEvent.click(within(filter).getByRole("radio", { name: "Movies" }));
    expect(
      within(collectionsGroup).getByRole("button", { name: "Edge of Your Seat" }),
    ).toBeInTheDocument();
  });
});
