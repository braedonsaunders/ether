import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { FakeServer } from "../mock/server";
import { kidsLibraryType } from "../pages/libraries/KidsSuggestions";
import type { VisibilityRule } from "../pages/libraries/browser/LibraryVisibility";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

type Route = (
  method: string,
  path: string,
  body: unknown,
  base: (path: string, method: string) => Promise<unknown>,
) => unknown;

/** Answers some requests in the test and passes the rest to the fake server. */
function extraRoutes(route: Route) {
  return (fake: FakeServer) => {
    const base = fake.fetch;
    const passThrough = async (path: string, method: string) =>
      (await base(`/ether/api${path}`, { method })).json();
    fake.fetch = async (input, init) => {
      const url = new URL(String(input), "http://localhost");
      const path = url.pathname.replace(/^\/ether\/api/, "") + url.search;
      const method = (init?.method ?? "GET").toUpperCase();
      const raw = typeof init?.body === "string" && init.body ? init.body : "";
      const body = raw ? JSON.parse(raw) : null;
      const out = await route(method, path, body, passThrough);
      if (out !== undefined) {
        fake.state.calls.push({ method, path, body });
        return new Response(JSON.stringify(out), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return base(input, init);
    };
  };
}

const KIDS_RULES: VisibilityRule[] = [
  {
    name: "Kids",
    action: "show",
    mediaType: "movie",
    match: "all",
    rules: [{ field: "tag", op: "in", value: ["kids"] }],
  },
];

const SUGGESTIONS = [
  { key: "101", type: "movie", title: "Paddington", year: 2014, contentRating: "PG" },
  { key: "102", type: "movie", title: "Moana", year: 2016, contentRating: "PG" },
];

describe("Kids library suggestions", () => {
  it("recognises a Kids library by its one Tag is kids rule", () => {
    const lib = { source: "catalogue" as const, mediaType: "movie", rules: KIDS_RULES };
    expect(kidsLibraryType(lib)).toBe("movie");
    expect(kidsLibraryType({ ...lib, mediaType: "show" })).toBe("show");
    expect(kidsLibraryType({ ...lib, source: "builtin" })).toBeNull();
    expect(kidsLibraryType({ ...lib, rules: [] })).toBeNull();
    expect(
      kidsLibraryType({
        ...lib,
        rules: [{ ...KIDS_RULES[0]!, rules: [{ field: "tag", op: "in", value: ["teens"] }] }],
      }),
    ).toBeNull();
  });

  it("suggests titles on an empty Kids library and tags the checked ones", async () => {
    const { fake } = renderApp(
      "/libraries/1",
      {},
      extraRoutes(async (method, path, _body, base) => {
        if (method === "POST" && path === "/libraries/1") {
          const lib = (await base(path, method)) as Record<string, unknown>;
          return {
            ...lib,
            name: "Kids Movies",
            source: "catalogue",
            mediaType: "movie",
            rules: KIDS_RULES,
          };
        }
        if (method === "POST" && path === "/catalog/browse?libraryId=1&countOnly=1")
          return { total: 0, pending: false, totalExact: true };
        if (method === "GET" && path.startsWith("/safety/viewers/kids/suggestions?"))
          return { items: SUGGESTIONS, total: 2, hasMore: false, nextOffset: 2 };
        if (method === "POST" && path === "/catalog/tags/bulk") return { changed: 1 };
        return undefined;
      }),
    );
    expect(
      await screen.findByText(
        "This library shows titles tagged kids, and none have that tag yet.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
    const status = screen
      .getByText("This library shows titles tagged kids, and none have that tag yet.")
      .closest("[role=status]")!;
    fireEvent.click(within(status as HTMLElement).getByRole("button", { name: "Suggest titles" }));

    const drawer = await screen.findByRole("dialog", {}, WAIT);
    const paddington = await within(drawer).findByRole("checkbox", { name: "Paddington" }, WAIT);
    const moana = within(drawer).getByRole("checkbox", { name: "Moana" });
    // Every suggestion starts unchecked; nothing is tagged until the owner checks it.
    expect(paddington).not.toBeChecked();
    expect(moana).not.toBeChecked();
    expect(calls(fake, "POST", "/catalog/tags/bulk")).toHaveLength(0);
    expect(calls(fake, "GET", "/safety/viewers/kids/suggestions")[0]!.path).toBe(
      "/safety/viewers/kids/suggestions?type=movie&age=family&offset=0&limit=100",
    );

    fireEvent.click(paddington);
    expect(paddington).toBeChecked();
    fireEvent.click(within(drawer).getByRole("button", { name: "Tag selected as kids" }));
    await waitFor(() => expect(calls(fake, "POST", "/catalog/tags/bulk")).toHaveLength(1), WAIT);
    expect(calls(fake, "POST", "/catalog/tags/bulk")[0]!.body).toEqual({
      keys: ["101"],
      add: ["kids"],
      remove: [],
    });
  });

  it("lists suggestions for another age group", async () => {
    const { fake } = renderApp(
      "/libraries/1?suggest=1",
      {},
      extraRoutes(async (method, path, _body, base) => {
        if (method === "POST" && path === "/libraries/1") {
          const lib = (await base(path, method)) as Record<string, unknown>;
          return { ...lib, source: "catalogue", mediaType: "movie", rules: KIDS_RULES };
        }
        if (method === "GET" && path.startsWith("/safety/viewers/kids/suggestions?"))
          return { items: [], total: 0, hasMore: false, nextOffset: 0 };
        return undefined;
      }),
    );
    // ?suggest=1 (the link from a viewer's Kids section) opens the drawer.
    const drawer = await screen.findByRole("dialog", {}, WAIT);
    expect(
      await within(drawer).findByText(
        "No titles to suggest for this age group. Every match already has the kids tag.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
    fireEvent.click(within(drawer).getByRole("button", { name: "Age group" }));
    const list = await waitFor(() => {
      const found = screen
        .getAllByRole("listbox", { hidden: true })
        .find((el) => el.tagName !== "SELECT" && within(el).queryByText("Ages 2–5"));
      expect(found).toBeTruthy();
      return found!;
    }, WAIT);
    fireEvent.click(within(list).getByText("Ages 2–5"));
    await waitFor(
      () =>
        expect(calls(fake, "GET", "/safety/viewers/kids/suggestions").map((c) => c.path)).toContain(
          "/safety/viewers/kids/suggestions?type=movie&age=preschool&offset=0&limit=100",
        ),
      WAIT,
    );
  });
});
