import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { beforeEach, describe, expect, it } from "vitest";
import { resetRegistryCache } from "../lib/extend";
import { calls } from "./harness";
import { renderAppWith } from "./routes";
import { normalizeOverlays, snapshotAsStyleOverride } from "../pages/metadata/model";

describe("rating source style overrides", () => {
  it("preserves selected and explicitly empty sources in preset snapshots", () => {
    expect(
      snapshotAsStyleOverride(normalizeOverlays({ ratingSources: ["imdb", "tmdb"] })).ratingSources,
    ).toEqual(["imdb", "tmdb"]);
    expect(snapshotAsStyleOverride(normalizeOverlays({ ratingSources: [] })).ratingSources).toEqual(
      [],
    );
    expect(
      snapshotAsStyleOverride(normalizeOverlays({ ratingSources: null })).ratingSources,
    ).toBeUndefined();
  });
});

const WAIT = { timeout: 4000 };

async function choose(label: string, option: string | RegExp) {
  fireEvent.click(await screen.findByRole("button", { name: label }, WAIT));
  fireEvent.click(await screen.findByRole("option", { name: option }, WAIT));
}

function applyLook(name: string | RegExp) {
  if (!screen.queryByRole("region", { name: "Presets" })) {
    fireEvent.click(screen.getByRole("button", { name: "Presets" }));
  }
  const presets = screen.getByRole("region", { name: "Presets" });
  fireEvent.click(within(presets).getByRole("button", { name }));
}

async function openStudioAction(name: string | RegExp) {
  if (!screen.queryByRole("menu")) {
    fireEvent.click(screen.getByRole("button", { name: "Poster studio actions" }));
  }
  return screen.findByRole("menuitem", { name }, WAIT);
}

function selectPaletteElement(name: string) {
  const rail = screen.getByRole("region", { name: "Poster elements and layers" });
  fireEvent.click(within(rail).getByRole("button", { name }));
}

function inspectorRegion() {
  return screen.getByRole("region", { name: "Poster inspector" });
}

function segmentedOption(groupLabel: string, optionLabel: string) {
  const group = within(inspectorRegion()).getByRole("group", { name: groupLabel });
  return within(group).getByRole("button", { name: optionLabel });
}

function lastCanvasCall(fake: Parameters<typeof calls>[0]) {
  return calls(fake, "GET", "/discovery/overlays/canvas/").at(-1);
}

const ARTWORK_TITLES = [
  {
    key: "1000000000000001",
    title: "Catalogue Movie",
    type: "movie",
    poster: "/ether/api/image?path=/movie.jpg&w=342",
  },
  {
    key: "2000000000000002",
    title: "Catalogue Show",
    type: "show",
    poster: "/ether/api/image?path=/show.jpg&w=342",
  },
  {
    key: "2000000000000003",
    title: "Another Movie",
    type: "movie",
    poster: "/ether/api/image?path=/other.jpg&w=342",
  },
];
const SHOW = "2000000000000010";

describe("Metadata episode orders", () => {
  it("selects a show, persists the owner order, previews canonical identities and resets viewer overrides", async () => {
    // Sam Rivera (viewer 2) follows the default until an override is saved.
    const overrides = new Map<number, { groupId: string; specials: string }>();
    const { fake } = renderAppWith("/metadata/episodes", (method, path, body) => {
      if (path === "/catalog/search")
        return {
          items: [
            {
              key: SHOW,
              title: "Fixture Show",
              type: "show",
              episodeOrder: {
                effective: { source: "tmdb", kind: "aired" },
                libraryDefault: { source: "tmdb", kind: "aired" },
                libraryName: "TV Shows",
              },
            },
          ],
        };
      if (!path.startsWith(`/metadata/shows/${SHOW}`)) return undefined;
      if (path.endsWith("/groups"))
        return [{ id: "dvd", name: "DVD order", type: 3, episode_count: 2 }];
      if (path.endsWith("/preview"))
        return [
          {
            key: "4000000100010002",
            title: "Second canonical episode",
            canonicalSeason: 1,
            canonicalEpisode: 2,
            group: "Disc 1",
            index: 1,
          },
        ];
      if (!path.includes("/users/")) return undefined;
      const id = Number(path.split("/").at(-1));
      if (method === "PUT") {
        overrides.set(id, body as { groupId: string; specials: string });
        return body;
      }
      if (method === "DELETE") overrides.delete(id);
      return overrides.get(id) ?? { groupId: "", specials: "last", inherited: id !== 0 };
    });

    fireEvent.change(await screen.findByLabelText("Find a show", {}, WAIT), {
      target: { value: "Fixture" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Search" }));
    fireEvent.click(await screen.findByRole("button", { name: "Fixture Show" }, WAIT));

    const drawer = await screen.findByRole("dialog", { name: "Fixture Show" });
    const defaults = await within(drawer).findByRole("region", { name: "Default order" });
    fireEvent.click(await within(defaults).findByRole("button", { name: "Episode order" }));
    fireEvent.click(await screen.findByRole("option", { name: /^DVD order/ }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save episode order" }));
    expect(await screen.findByText("Second canonical episode")).toBeInTheDocument();
    await waitFor(() =>
      expect(
        calls(fake, "PUT", `/metadata/shows/${SHOW}/users/0`).some(
          (c) => (c.body as { groupId: string }).groupId === "dvd",
        ),
      ).toBe(true),
    );

    // Viewers are listed with their override state, not picked from a dropdown.
    const overridesList = within(drawer).getByRole("region", { name: "Viewer overrides" });
    const sam = (await within(overridesList).findByText("Sam Rivera")).closest("li")!;
    expect(await within(sam).findByText("Uses default")).toBeInTheDocument();
    fireEvent.click(within(sam).getByRole("button", { name: "Sam Rivera" }));
    const viewer = await screen.findByRole("dialog", { name: "Fixture Show for Sam Rivera" });
    expect(await within(viewer).findByText(/uses the default order/)).toBeInTheDocument();
    expect(within(viewer).queryByRole("button", { name: "Use default" })).toBeNull();

    fireEvent.click(within(viewer).getByRole("button", { name: "Episode order" }));
    fireEvent.click(await screen.findByRole("option", { name: /^DVD order/ }));
    fireEvent.click(within(viewer).getByRole("button", { name: "Save episode order" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", `/metadata/shows/${SHOW}/users/2`)).toHaveLength(1),
    );
    await waitFor(() =>
      expect(within(sam).getByText("Custom for this viewer")).toBeInTheDocument(),
    );

    fireEvent.click(await within(viewer).findByRole("button", { name: "Use default" }));
    await waitFor(() =>
      expect(calls(fake, "DELETE", `/metadata/shows/${SHOW}/users/2`)).toHaveLength(1),
    );
    await waitFor(() => expect(within(sam).getByText("Uses default")).toBeInTheDocument());
  });
});

describe("Metadata poster studio", () => {
  beforeEach(() => {
    window.localStorage.clear();
    resetRegistryCache();
  });

  it("previews a preset without saving, compares originals, discards and persists the complete design", async () => {
    const { fake } = renderAppWith("/metadata", (_method, path) =>
      path === "/collections/preview" ? { items: [ARTWORK_TITLES[0]!], total: 1 } : undefined,
    );
    await screen.findByRole("button", { name: "Presets" }, WAIT);
    applyLook("Spotlight");
    expect(calls(fake, "PUT", "/discovery/overlays/settings")).toHaveLength(0);
    await waitFor(() => {
      const req = lastCanvasCall(fake);
      expect(req).toBeDefined();
      const settings = JSON.parse(
        new URL(req!.path, "http://localhost").searchParams.get("settings")!,
      );
      expect(settings).toMatchObject({ style: "solid", size: "large", ratingLayout: "pills" });
    }, WAIT);

    selectPaletteElement("Rating badges");
    expect(segmentedOption("Finish", "Solid")).toHaveAttribute("aria-pressed", "true");

    fireEvent.click(screen.getByRole("button", { name: "Compare" }));
    const original = await screen.findByRole("img", {
      name: "Catalogue Movie Original",
    });
    expect(
      JSON.parse(
        new URL(original.getAttribute("src")!, "http://localhost").searchParams.get("settings")!,
      ),
    ).toMatchObject({ enabled: false });

    fireEvent.click(screen.getByRole("button", { name: "Discard" }));
    selectPaletteElement("Rating badges");
    await waitFor(() =>
      expect(segmentedOption("Finish", "Glass")).toHaveAttribute("aria-pressed", "true"),
    );

    fireEvent.click(segmentedOption("Badge size", "Large"));
    fireEvent.click(within(inspectorRegion()).getByRole("button", { name: "Accent color" }));
    fireEvent.click(await screen.findByRole("button", { name: "#c0a6d8" }, WAIT));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/discovery/overlays/settings").at(-1)?.body).toMatchObject({
        size: "large",
        accent: "#c0a6d8",
        style: "glass",
        position: "bottom",
      }),
    );
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeDisabled());
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).not.toBeInTheDocument();
  });

  it("keeps the header compact and picks preview languages by name", async () => {
    const { fake } = renderAppWith("/metadata/artwork", (_method, path) =>
      path === "/collections/preview" ? { items: [ARTWORK_TITLES[0]!], total: 1 } : undefined,
    );
    await screen.findByRole("tablist", { name: "Left panel" }, WAIT);
    const leftRail = screen.getByRole("region", { name: "Poster elements and layers" });
    const inspector = inspectorRegion();
    expect(within(leftRail).queryByRole("tablist", { name: "Metadata sections" })).toBeNull();
    expect(within(inspector).queryByRole("tablist", { name: "Metadata sections" })).toBeNull();
    const header = screen.getByRole("heading", { name: "Metadata", level: 1 }).closest("header")!;
    const tabs = within(header).getByRole("tablist", { name: "Metadata sections" });
    expect(within(tabs).getByRole("tab", { name: "Posters" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(within(header).queryByRole("region", { name: "Metadata status" })).toBeNull();
    expect(within(header).queryByText("Saved design")).toBeNull();
    expect(screen.queryByText(/^(Rendered cache|Rendered posters)$/)).toBeNull();
    expect(screen.queryByRole("button", { name: /Clear rendered/ })).toBeNull();
    expect(calls(fake, "GET", "/discovery/overlays/cache")).toHaveLength(0);

    fireEvent.click(await openStudioAction("Preview context…"));
    const langButton = await screen.findByRole("button", { name: "Preview language" }, WAIT);
    expect(langButton).toHaveTextContent("English");
    await choose("Preview language", "French");
    expect(langButton).toHaveTextContent("French");
    await waitFor(() => {
      const req = lastCanvasCall(fake);
      expect(req).toBeDefined();
      expect(new URL(req!.path, "http://localhost").searchParams.get("lang")).toBe("fr");
    }, WAIT);
  });

  it("loads real catalogue posters, refreshes to a different title and supports Shelf, Compare and 16:9 views", async () => {
    const { fake } = renderAppWith("/metadata/posters", (_method, path) =>
      path === "/collections/preview"
        ? {
            items: [...ARTWORK_TITLES, { key: "missing", title: "No poster", type: "movie" }],
            total: 4,
          }
        : undefined,
    );
    const canvas = await screen.findByRole("main", { name: "Metadata preview" }, WAIT);
    await within(canvas).findByRole("application", { name: "Poster editor canvas" }, WAIT);
    const initialImg = within(canvas).getByRole("img");
    const initialTitle = initialImg.getAttribute("alt")!;
    const initialPath = lastCanvasCall(fake)!.path;
    expect(initialPath).toContain("/discovery/overlays/canvas/");

    applyLook("Spotlight");
    fireEvent.click(await openStudioAction("Try another artwork"));
    await waitFor(() => {
      const nextPath = lastCanvasCall(fake)!.path;
      expect(nextPath.split("?")[0]).not.toBe(initialPath.split("?")[0]);
    }, WAIT);
    expect(within(canvas).getByRole("img").getAttribute("alt")).not.toBe(initialTitle);
    expect(calls(fake, "PUT", "/discovery/overlays/settings")).toHaveLength(0);
    expect(calls(fake, "POST", "/collections/preview")).toHaveLength(1);

    fireEvent.click(screen.getByRole("button", { name: /^Shelf/ }));
    const images = within(canvas).getAllByRole("img");
    expect(images).toHaveLength(3);
    expect(new Set(images.map((img) => img.getAttribute("src")!.split("?")[0])).size).toBe(3);
    for (const img of images) expect(img.getAttribute("src")).toContain("/overlays/preview/");

    fireEvent.click(screen.getByRole("button", { name: "Compare" }));
    expect(within(canvas).getAllByRole("img")).toHaveLength(2);

    fireEvent.click(await openStudioAction("16:9"));
    const landscapeImg = within(canvas).getByRole("img", { name: /16:9 landscape card/ });
    expect(
      new URL(landscapeImg.getAttribute("src")!, "http://localhost").searchParams.get("aspect"),
    ).toBe("landscape");
  });

  it("shows a truthful empty state, supports reloading and disables random refresh for one title", async () => {
    let items: typeof ARTWORK_TITLES = [];
    renderAppWith("/metadata/posters", (_method, path) =>
      path === "/collections/preview" ? { items, total: items.length } : undefined,
    );
    expect(await screen.findByText("No catalogue artwork yet", {}, WAIT)).toBeInTheDocument();
    expect(await openStudioAction("Try another artwork")).toBeDisabled();
    fireEvent.keyDown(document, { key: "Escape" });
    items = [ARTWORK_TITLES[0]!];
    fireEvent.click(screen.getByRole("button", { name: "Reload catalogue artwork" }));
    expect(await screen.findByRole("img", { name: "Catalogue Movie" }, WAIT)).toBeInTheDocument();
    expect(await openStudioAction("Try another artwork")).toBeDisabled();
  });

  it("retries a catalogue failure without losing design edits", async () => {
    let failed = true;
    renderAppWith("/metadata/posters", (_method, path) => {
      if (path === "/collections/preview")
        return failed
          ? new Response("Catalogue unavailable", { status: 503 })
          : { items: [ARTWORK_TITLES[0]!], total: 1 };
      return undefined;
    });
    const canvas = await screen.findByRole("main", { name: "Metadata preview" }, WAIT);
    const retry = await within(canvas).findByRole("button", { name: "Try again" }, WAIT);
    applyLook("Spotlight");
    failed = false;
    fireEvent.click(retry);
    expect(await screen.findByRole("img", { name: "Catalogue Movie" }, WAIT)).toBeInTheDocument();
    selectPaletteElement("Rating badges");
    expect(segmentedOption("Finish", "Solid")).toHaveAttribute("aria-pressed", "true");
  });

  it("explains unavailable badges and keeps preset detail choices in the draft", async () => {
    const { fake } = renderAppWith("/metadata/posters", (_method, path, _body, query) => {
      if (path === "/collections/preview") return { items: [ARTWORK_TITLES[0]], total: 1 };
      if (path.startsWith("/discovery/overlays/explain/")) {
        const settings = JSON.parse(query.get("settings")!);
        return {
          labels: ["TMDB 8.3/10"],
          layers: [
            {
              key: "ratings",
              state: settings.ratings ? "ready" : "off",
              labels: ["TMDB 8.3/10"],
              reason: "Catalogue score",
            },
            {
              key: "quality",
              state: settings.quality ? "unavailable" : "off",
              labels: [],
              reason: "No verified playback yet",
            },
            {
              key: "details",
              state: settings.details ? "ready" : "off",
              labels: ["2024 · 120m"],
              reason: "Catalogue details",
            },
          ],
        };
      }
      return undefined;
    });
    await screen.findByRole("button", { name: "Presets" }, WAIT);
    applyLook("Cinema");
    selectPaletteElement("Rating badges");
    const inspector = inspectorRegion();
    expect(await within(inspector).findByText("TMDB 8.3/10", {}, WAIT)).toBeInTheDocument();
    expect(await within(inspector).findByText("2024 · 120m", {}, WAIT)).toBeInTheDocument();
    expect(within(inspector).getByLabelText("Title details")).toBeChecked();

    selectPaletteElement("Quality mark");
    expect(
      await within(inspector).findByText("No verified playback yet", {}, WAIT),
    ).toBeInTheDocument();

    applyLook("Minimal");
    selectPaletteElement("Rating badges");
    expect(within(inspector).getByLabelText("Title details")).not.toBeChecked();
    await waitFor(() => expect(screen.queryByText("2024 · 120m")).not.toBeInTheDocument(), WAIT);
    expect(calls(fake, "PUT", "/discovery/overlays/settings")).toHaveLength(0);
  });

  it("shows Rating style only when Rating badges is on and saves One combined score", async () => {
    const { fake } = renderAppWith("/metadata/posters", (_method, path) =>
      path === "/collections/preview" ? { items: [ARTWORK_TITLES[0]!], total: 1 } : undefined,
    );
    await screen.findByRole("tablist", { name: "Left panel" }, WAIT);
    selectPaletteElement("Rating badges");
    const inspector = inspectorRegion();
    expect(segmentedOption("Score display", "Combined score")).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    expect(await within(inspector).findByText("8.6", {}, WAIT)).toBeInTheDocument();

    fireEvent.click(segmentedOption("Score display", "Each source"));
    expect(segmentedOption("Score display", "Each source")).toHaveAttribute("aria-pressed", "true");
    expect(await within(inspector).findByText("TMDB 8.6", {}, WAIT)).toBeInTheDocument();
    await waitFor(() => {
      const req = lastCanvasCall(fake);
      expect(req).toBeDefined();
      const settings = JSON.parse(
        new URL(req!.path, "http://localhost").searchParams.get("settings")!,
      );
      expect(settings).toMatchObject({ ratings: true, ratingStyle: "sources" });
    }, WAIT);

    fireEvent.click(segmentedOption("Score display", "Combined score"));
    expect(segmentedOption("Score display", "Combined score")).toHaveAttribute(
      "aria-pressed",
      "true",
    );
    expect(await within(inspector).findByText("8.6", {}, WAIT)).toBeInTheDocument();
    await waitFor(() => {
      const req = lastCanvasCall(fake);
      expect(req).toBeDefined();
      const settings = JSON.parse(
        new URL(req!.path, "http://localhost").searchParams.get("settings")!,
      );
      expect(settings).toMatchObject({ ratings: true, ratingStyle: "combined" });
    }, WAIT);

    fireEvent.click(within(inspector).getByRole("button", { name: "Remove layer" }));
    expect(within(inspector).queryByRole("group", { name: "Score display" })).toBeNull();
    const leftRail = screen.getByRole("region", { name: "Poster elements and layers" });
    expect(within(leftRail).getByRole("button", { name: "Rating badges" })).toHaveAttribute(
      "aria-pressed",
      "false",
    );

    selectPaletteElement("Rating badges");
    expect(segmentedOption("Score display", "Combined score")).toHaveAttribute(
      "aria-pressed",
      "true",
    );

    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/discovery/overlays/settings").at(-1)?.body).toMatchObject({
        ratings: true,
        ratingStyle: "combined",
      }),
    );
  });

  it("clears the previous viewer's badge evidence when the next viewer lookup fails", async () => {
    renderAppWith("/metadata/posters", (_method, path, _body, query) => {
      if (path === "/collections/preview") return { items: [ARTWORK_TITLES[0]], total: 1 };
      if (path.startsWith("/discovery/overlays/explain/")) {
        if (query.get("userId") === "2") return new Response("Unavailable", { status: 503 });
        return {
          labels: ["4K · DV"],
          layers: [
            {
              key: "quality",
              state: "ready",
              labels: ["4K · DV"],
              reason: "Owner's verified playback",
            },
          ],
        };
      }
      return undefined;
    });
    await screen.findByRole("tablist", { name: "Left panel" }, WAIT);
    expect(await screen.findByText("4K · DV", {}, WAIT)).toBeInTheDocument();
    fireEvent.click(await openStudioAction("Preview context…"));
    await choose("Preview as", "Sam Rivera");
    expect(screen.queryByText("4K · DV")).not.toBeInTheDocument();
    await screen.findByRole("button", { name: "Retry title data" });
    expect(screen.queryByText("4K · DV")).not.toBeInTheDocument();
  });

  it("keeps an unsuccessful save editable and supports retry", async () => {
    let failed = true;
    const { fake } = renderAppWith("/metadata/posters", (method, path) => {
      if (method === "PUT" && path === "/discovery/overlays/settings" && failed)
        return new Response("Storage unavailable", { status: 500 });
      return undefined;
    });
    await screen.findByRole("tablist", { name: "Left panel" }, WAIT);
    selectPaletteElement("Rating badges");
    fireEvent.click(segmentedOption("Placement", "Top"));
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await screen.findByRole("alert");
    expect(segmentedOption("Placement", "Top")).toHaveAttribute("aria-pressed", "true");
    failed = false;
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls(fake, "PUT", "/discovery/overlays/settings")).toHaveLength(2));
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeDisabled());
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).not.toBeInTheDocument();
  });

  it("hides From plugins when no plugin declares poster badges and toggles disabledBadgeSets when present", async () => {
    let badgeDescriptors: unknown[] = [];
    const { fake: emptyFake, unmount } = renderAppWith(
      "/metadata/posters",
      (_method, path, _body, query) => {
        if (path === "/collections/preview") return { items: [ARTWORK_TITLES[0]!], total: 1 };
        if (path === "/extend/registry" && query.get("kinds") === "posterBadge") {
          return { version: 1, descriptors: badgeDescriptors };
        }
        return undefined;
      },
    );
    const emptyInspector = await screen.findByRole("region", { name: "Poster inspector" }, WAIT);
    await waitFor(() => expect(calls(emptyFake, "GET", "/extend/registry")).not.toHaveLength(0));
    expect(within(emptyInspector).queryByText("Plugin badges")).not.toBeInTheDocument();
    expect(screen.queryByText("From plugins")).not.toBeInTheDocument();
    unmount();
    resetRegistryCache();

    badgeDescriptors = [
      {
        kind: "posterBadge",
        id: "plugin:org.example.anime/dub_languages",
        owner: "org.example.anime",
        label: { resolved: "Dub languages" },
        hint: { resolved: "Spoken dub languages available for anime." },
        group: "Anime Hub",
        meta: {
          key: "dub_languages",
          layerKey: "plugin:org.example.anime:dub_languages",
          pluginName: "Anime Hub",
        },
      },
      {
        kind: "posterBadge",
        id: "plugin:org.example.editions/editions",
        owner: "org.example.editions",
        label: { resolved: "Editions" },
        group: "Cinema Cuts",
        meta: {
          key: "editions",
          layerKey: "plugin:org.example.editions:editions",
          pluginName: "Cinema Cuts",
        },
      },
    ];
    const { fake } = renderAppWith("/metadata/posters", (_method, path, _body, query) => {
      if (path === "/collections/preview") return { items: [ARTWORK_TITLES[0]!], total: 1 };
      if (path === "/extend/registry" && query.get("kinds") === "posterBadge") {
        return { version: 2, descriptors: badgeDescriptors };
      }
      return undefined;
    });
    const inspector = await screen.findByRole("region", { name: "Poster inspector" }, WAIT);
    const pluginSection = (await within(inspector).findByText("Plugin badges", {}, WAIT)).closest(
      "details",
    )!;
    const dubSwitch = within(pluginSection).getByRole("switch", {
      name: "Dub languages · Anime Hub",
    });
    const editionsSwitch = within(pluginSection).getByRole("switch", {
      name: "Editions · Cinema Cuts",
    });
    expect(dubSwitch).toBeChecked();
    expect(editionsSwitch).toBeChecked();
    expect(
      within(pluginSection).getByText("Spoken dub languages available for anime."),
    ).toBeInTheDocument();

    fireEvent.click(dubSwitch);
    expect(dubSwitch).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/discovery/overlays/settings").at(-1)?.body).toMatchObject({
        disabledBadgeSets: ["org.example.anime:dub_languages"],
      }),
    );
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeDisabled());
    expect(screen.queryByRole("region", { name: "Unsaved changes" })).not.toBeInTheDocument();

    fireEvent.click(dubSwitch);
    expect(dubSwitch).toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls(fake, "PUT", "/discovery/overlays/settings").at(-1)?.body).toMatchObject({
        disabledBadgeSets: [],
      }),
    );
  });

  it("keeps the Plex metadata switch off the Posters page", async () => {
    renderAppWith("/metadata/posters", () => undefined);
    await screen.findByRole("button", { name: "Presets" }, WAIT);
    expect(screen.queryByLabelText("Use Plex's metadata for Plex apps")).toBeNull();
  });

  it("saves the Plex metadata switch from Apps › Plex › Account", async () => {
    const { fake } = renderAppWith("/apps/plex/account", () => undefined);
    const toggle = await screen.findByLabelText("Use Plex's metadata for Plex apps", {}, WAIT);
    // On by default: a config that never set it shows the switch on.
    expect(toggle).toBeChecked();
    fireEvent.click(toggle);
    await waitFor(() => expect(calls(fake, "PUT", "/config/plex")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/plex")[0]!.body).toEqual({ usePlexMetadata: false });
  });

  it("opens Recommendations at /recommendations", async () => {
    renderAppWith("/recommendations", () => undefined);
    expect(await screen.findByRole("heading", { name: "Home Screens" }, WAIT)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Home Screens" })).toHaveAttribute(
      "href",
      "/recommendations",
    );
  });
});
