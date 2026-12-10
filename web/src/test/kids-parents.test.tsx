import { fireEvent, screen, waitFor } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { FakeServer } from "../mock/server";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

type Route = (method: string, path: string, body: unknown) => unknown;

function extraRoutes(route: Route) {
  return (fake: FakeServer) => {
    const base = fake.fetch;
    fake.fetch = async (input, init) => {
      const url = new URL(String(input), "http://localhost");
      const path = url.pathname.replace(/^\/ether\/api/, "") + url.search;
      const method = (init?.method ?? "GET").toUpperCase();
      const raw = typeof init?.body === "string" && init.body ? init.body : "";
      const body = raw ? JSON.parse(raw) : null;
      const out = route(method, path, body);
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

const POLICY = {
  blockedGenres: [],
  blockedKeywords: [],
  remoteDisabled: false,
  maxBitrateKbps: 0,
  allowedHours: [],
  timezone: "UTC",
};

type Ref = { id: number; name: string };

function detail(kids: boolean, parents: Ref[] = [], parentOf: Ref[] = []) {
  return {
    kids: {
      state: kids ? "kids" : "off",
      checks: { rating: kids, noAdult: true, tag: kids, library: kids },
      kidsLibraries: [],
      adultLibraries: [],
      adultAccess: [],
      age: "family",
    },
    parents,
    parentOf,
  };
}

describe("Parents of a Kids account", () => {
  it("picks parents on the kid's page, never the owner, the kid or another kid", async () => {
    let parents: Ref[] = [];
    const { fake } = renderApp(
      "/viewers/3/limits",
      {},
      extraRoutes((method, path, body) => {
        if (method === "GET" && path === "/safety/policies/3") return POLICY;
        if (method === "GET" && path === "/safety/viewers/status")
          return { viewers: { "3": "kids", "4": "kids" } };
        if (method === "GET" && path === "/safety/viewers/3") return detail(true, parents);
        if (method === "PUT" && path === "/safety/viewers/3/parents") {
          const ids = (body as { parents: number[] }).parents;
          parents = ids.map((id) => ({ id, name: id === 2 ? "Sam Rivera" : String(id) }));
          return detail(true, parents);
        }
        return undefined;
      }),
    );
    expect(
      await screen.findByText(
        "Parents can change this kid's watch time, bedtime and messages from their own account page. Libraries and the Kids switch stay with you.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Add a parent" }));
    // Parents are added one at a time: no "Select all".
    expect(screen.queryByRole("button", { name: "Select all" })).toBeNull();
    const sam = await screen.findByRole("option", { name: /Sam Rivera/ }, WAIT);
    const names = screen.getAllByRole("option").map((o) => o.textContent ?? "");
    expect(names.some((n) => n.includes("Alex Rivera"))).toBe(false); // the owner
    expect(names.some((n) => n.includes("The Kids"))).toBe(false); // the kid
    expect(names.some((n) => n.includes("Jordan Lee"))).toBe(false); // another Kids account
    fireEvent.click(sam);
    await waitFor(
      () =>
        expect(calls(fake, "PUT", "/safety/viewers/3/parents")[0]?.body).toEqual({
          parents: [2],
        }),
      WAIT,
    );
    await waitFor(
      () => expect(screen.getByRole("list", { name: "Parents" })).toHaveTextContent("Sam Rivera"),
      WAIT,
    );
    // A linked parent is removed with its own button.
    fireEvent.click(screen.getByRole("button", { name: "Remove Sam Rivera as a parent" }));
    await waitFor(
      () =>
        expect(calls(fake, "PUT", "/safety/viewers/3/parents")[1]?.body).toEqual({ parents: [] }),
      WAIT,
    );
    await waitFor(
      () => expect(screen.getByRole("button", { name: "Add a parent" })).toBeEnabled(),
      WAIT,
    );
    fireEvent.click(screen.getByRole("button", { name: "Add a parent" }));
    fireEvent.click(await screen.findByRole("option", { name: /Sam Rivera/ }, WAIT));
    await waitFor(
      () =>
        expect(calls(fake, "PUT", "/safety/viewers/3/parents")[2]?.body).toEqual({ parents: [2] }),
      WAIT,
    );
    await screen.findByRole("list", { name: "Parents" }, WAIT);

    // Turning the Kids account off says the parents lose access.
    const toggle = screen.getByRole("switch", { name: "Kids account" });
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    fireEvent.click(toggle);
    expect(
      await screen.findByText(
        "Parents lose access to The Kids while the Kids account is off.",
        {},
        WAIT,
      ),
    ).toBeInTheDocument();
  });

  it("shows who a parent is a parent of", async () => {
    renderApp(
      "/viewers/2/limits",
      {},
      extraRoutes((method, path) => {
        if (method === "GET" && path === "/safety/policies/2") return POLICY;
        if (method === "GET" && path === "/safety/viewers/status")
          return { viewers: { "3": "kids" } };
        if (method === "GET" && path === "/safety/viewers/2")
          return detail(false, [], [{ id: 3, name: "The Kids" }]);
        return undefined;
      }),
    );
    expect(await screen.findByText("Parent of", {}, WAIT)).toBeInTheDocument();
    expect(document.querySelector("[data-parent-of]")).toHaveTextContent("The Kids");
    // Not a Kids account and no parents: no picker.
    expect(screen.queryByRole("button", { name: "Add a parent" })).toBeNull();
  });
});
