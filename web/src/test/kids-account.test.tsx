import { fireEvent, screen, waitFor, within } from "@testing-library/react";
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

const WATCH = {
  day: "2026-03-10",
  timezone: "UTC",
  resetsAt: "2026-03-11T00:00:00Z",
  limitMinutes: 60,
  bonusMinutes: 0,
  usedSeconds: 1800,
  leftSeconds: 1800,
  limited: true,
  exhausted: false,
  episodesInARow: 3,
  sittingItems: 1,
  inARowReached: false,
};

function detail(kids: boolean, age = "family") {
  return {
    kids: {
      state: kids ? "kids" : "off",
      checks: { rating: kids, noAdult: true, tag: kids, library: kids },
      kidsLibraries: [],
      adultLibraries: [],
      adultAccess: [],
      age,
    },
    watch: WATCH,
  };
}

describe("Kids account", () => {
  it("shows the badge for kids accounts only", async () => {
    renderApp(
      "/viewers",
      {},
      extraRoutes((method, path) =>
        method === "GET" && path === "/safety/viewers/status"
          ? { viewers: { "3": "kids" } }
          : undefined,
      ),
    );
    const kids = (await screen.findByText("The Kids", {}, WAIT)).closest("tr")!;
    expect(await within(kids).findByText("Kids account", {}, WAIT)).toBeInTheDocument();
    const sam = screen.getByText("Sam Rivera").closest("tr")!;
    expect(within(sam).queryByText("Kids account")).toBeNull();
  });

  it("turns the switch on, and off with the choice to undo or keep", async () => {
    let on = false;
    const { fake } = renderApp(
      "/viewers/3/limits",
      {},
      extraRoutes((method, path, body) => {
        if (method === "GET" && path === "/safety/policies/3") return POLICY;
        if (method === "GET" && path === "/safety/viewers/status")
          return { viewers: on ? { "3": "kids" } : {} };
        if (method === "GET" && path === "/safety/viewers/3") return detail(on);
        if (method === "POST" && path === "/safety/viewers/3/kids") {
          on = (body as { enabled: boolean }).enabled;
          return detail(on);
        }
        return undefined;
      }),
    );
    const toggle = await screen.findByRole("switch", { name: "Kids account" }, WAIT);
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    expect(toggle).not.toBeChecked();
    expect(
      screen.getByText("Kids account: strict rating, kids tag and Kids label"),
    ).toBeInTheDocument();
    expect(screen.getByText(/Based on common pediatric guidance/)).toBeInTheDocument();
    fireEvent.click(toggle);
    await waitFor(
      () => expect(calls(fake, "POST", "/safety/viewers/3/kids")).toHaveLength(1),
      WAIT,
    );
    expect(calls(fake, "POST", "/safety/viewers/3/kids")[0]!.body).toEqual({
      enabled: true,
      age: "family",
      timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    });
    await waitFor(() => expect(toggle).toBeChecked(), WAIT);
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    // The viewer header shows the badge too.
    expect(await screen.findByRole("heading", { name: /Kids account/ }, WAIT)).toBeInTheDocument();

    // Off asks whether to undo the kids settings or keep them.
    fireEvent.click(toggle);
    const ask = await screen.findByRole("dialog", {}, WAIT);
    expect(within(ask).getByText("Turn off Kids account?")).toBeInTheDocument();
    fireEvent.click(within(ask).getByRole("button", { name: "Keep the other settings" }));
    await waitFor(
      () => expect(calls(fake, "POST", "/safety/viewers/3/kids")).toHaveLength(2),
      WAIT,
    );
    expect(calls(fake, "POST", "/safety/viewers/3/kids")[1]!.body).toEqual({
      enabled: false,
      undo: false,
      timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    });
    await waitFor(() => expect(toggle).not.toBeChecked(), WAIT);
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);

    fireEvent.click(toggle);
    await waitFor(() => expect(toggle).toBeChecked(), WAIT);
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    fireEvent.click(toggle);
    fireEvent.click(
      within(await screen.findByRole("dialog", {}, WAIT)).getByRole("button", {
        name: "Undo kids settings",
      }),
    );
    await waitFor(
      () => expect(calls(fake, "POST", "/safety/viewers/3/kids")).toHaveLength(4),
      WAIT,
    );
    expect(calls(fake, "POST", "/safety/viewers/3/kids")[3]!.body).toEqual({
      enabled: false,
      undo: true,
      timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
    });
  });

  it("shows today's watch time, adds bonus time and messages the viewer", async () => {
    const { fake } = renderApp(
      "/viewers/3",
      {},
      extraRoutes((method, path) => {
        if (method === "GET" && path === "/safety/viewers/3") return detail(true);
        if (method === "POST" && path === "/safety/viewers/3/bonus")
          return { ...WATCH, bonusMinutes: 30, leftSeconds: 3600 };
        if (method === "POST" && path === "/safety/viewers/3/message")
          return { streams: 1, shown: 1, plex: 0, stopped: 0 };
        return undefined;
      }),
    );
    expect(await screen.findByText("Watch time today", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByText("1 of 3 episodes in a row.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /^Add 30.* for today$/ }));
    await waitFor(
      () =>
        expect(calls(fake, "POST", "/safety/viewers/3/bonus")[0]?.body).toEqual({ minutes: 30 }),
      WAIT,
    );
    expect(await screen.findByText(/bonus time/, {}, WAIT)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Message this viewer's streams" }));
    const dialog = await screen.findByRole("dialog", {}, WAIT);
    fireEvent.change(within(dialog).getByLabelText("Message"), {
      target: { value: "Dinner is ready" },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: "Send" }));
    await waitFor(
      () =>
        expect(calls(fake, "POST", "/safety/viewers/3/message")[0]?.body).toEqual({
          message: "Dinner is ready",
          stop: false,
        }),
      WAIT,
    );
  });

  it("keeps every kids setting in one Kids section and changes the age group", async () => {
    let age = "family";
    const { fake } = renderApp(
      "/viewers/3/limits",
      {},
      extraRoutes((method, path, body) => {
        if (method === "GET" && path === "/safety/policies/3")
          return {
            ...POLICY,
            kidsAge: age,
            dailyMinutesSchoolDay: 120,
            pausedStopMinutes: 15,
            bedtime: { time: "20:30", weekendTime: "21:30", wakeTime: "06:00", timezone: "UTC" },
          };
        if (method === "GET" && path === "/safety/viewers/status")
          return { viewers: { "3": "kids" } };
        if (method === "GET" && path === "/safety/viewers/3") return detail(true, age);
        if (method === "POST" && path === "/safety/viewers/3/kids") {
          age = (body as { age: string }).age;
          return detail(true, age);
        }
        return undefined;
      }),
    );
    expect(await screen.findByRole("heading", { name: "Kids" }, WAIT)).toBeInTheDocument();
    const toggle = await screen.findByRole("switch", { name: "Kids account" }, WAIT);
    await waitFor(() => expect(toggle).toBeEnabled(), WAIT);
    // Watch time, bonus time, bedtime, warnings and the paused stop sit in it.
    expect(screen.getByRole("spinbutton", { name: "Daily limit on school days" })).toHaveValue(120);
    expect(screen.getByRole("button", { name: /^Add 15.* for today$/ })).toBeInTheDocument();
    expect(screen.getByLabelText("Bedtime on weekend nights")).toHaveValue("21:30");
    expect(
      screen.getByRole("switch", { name: "Warn before a limit stops playback" }),
    ).toBeChecked();
    expect(screen.getByRole("textbox", { name: "Bedtime stop message" })).toBeInTheDocument();
    expect(screen.getByRole("spinbutton", { name: "Stop paused streams" })).toHaveValue(15);

    fireEvent.click(screen.getByRole("button", { name: "Age group" }));
    // The picker's own list, not a hidden native <select>.
    const list = await waitFor(() => {
      const found = screen
        .getAllByRole("listbox", { hidden: true })
        .find((el) => el.tagName !== "SELECT" && within(el).queryByText("Ages 13–17"));
      expect(found).toBeTruthy();
      return found!;
    }, WAIT);
    fireEvent.click(within(list).getByText("Ages 13–17"));
    await waitFor(
      () =>
        expect(calls(fake, "POST", "/safety/viewers/3/kids")[0]?.body).toEqual({
          enabled: true,
          age: "teens",
          timeZone: Intl.DateTimeFormat().resolvedOptions().timeZone,
        }),
      WAIT,
    );
  });

  it("picks the weekend, and the limit and bedtime rows follow it", async () => {
    const { fake } = renderApp(
      "/viewers/3/limits",
      {},
      extraRoutes((method, path) => {
        if (method === "GET" && path === "/safety/policies/3")
          return {
            ...POLICY,
            dailyMinutesSchoolDay: 120,
            dailyMinutesWeekend: 180,
            bedtime: { time: "20:30", weekendTime: "21:30", wakeTime: "06:00", timezone: "UTC" },
          };
        if (method === "GET" && path === "/safety/viewers/status") return { viewers: {} };
        if (method === "GET" && path === "/safety/viewers/3") return detail(false);
        if (method === "PUT" && path === "/safety/policies/3") return { ok: true };
        return undefined;
      }),
    );
    const weekend = await screen.findByRole("button", { name: "Weekend" }, WAIT);
    expect(weekend).toHaveTextContent("Saturday and Sunday");
    expect(screen.getByText("Minutes, Monday to Friday. 0 is no limit.")).toBeInTheDocument();
    expect(screen.getByText("Minutes, Saturday and Sunday. 0 is no limit.")).toBeInTheDocument();
    expect(screen.getByText("Sunday to Thursday nights.")).toBeInTheDocument();
    expect(
      screen.getByText("Friday and Saturday nights. Leave empty to use the school-night time."),
    ).toBeInTheDocument();

    fireEvent.click(weekend);
    const list = await waitFor(() => {
      const found = screen
        .getAllByRole("listbox", { hidden: true })
        .find((el) => el.tagName !== "SELECT" && within(el).queryByText("Friday and Saturday"));
      expect(found).toBeTruthy();
      return found!;
    }, WAIT);
    fireEvent.click(within(list).getByText("Friday and Saturday"));
    expect(
      await screen.findByText("Minutes, Sunday to Thursday. 0 is no limit.", {}, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByText("Minutes, Friday and Saturday. 0 is no limit.")).toBeInTheDocument();
    expect(screen.getByText("Saturday to Wednesday nights.")).toBeInTheDocument();
    expect(
      screen.getByText("Thursday and Friday nights. Leave empty to use the school-night time."),
    ).toBeInTheDocument();
    expect(screen.queryByText("Sunday to Thursday nights.")).toBeNull();

    fireEvent.click(await screen.findByRole("button", { name: /Save changes/ }, WAIT));
    await waitFor(() => expect(calls(fake, "PUT", "/safety/policies/3")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/safety/policies/3")[0]!.body).toMatchObject({ weekend: "fri-sat" });
  });

  it("links a Kids account to suggested titles while no title has the kids tag", async () => {
    renderApp(
      "/viewers/3/limits",
      {},
      extraRoutes((method, path) => {
        if (method === "GET" && path === "/safety/policies/3") return POLICY;
        if (method === "GET" && path === "/safety/viewers/status")
          return { viewers: { "3": "kids" } };
        if (method === "GET" && path === "/safety/viewers/3") {
          const d = detail(true);
          return {
            ...d,
            kids: {
              ...d.kids,
              kidsLibraries: [
                { id: 41, name: "Kids Movies", mediaType: "movie" },
                { id: 42, name: "Kids TV", mediaType: "show" },
              ],
            },
          };
        }
        if (method === "GET" && path === "/catalog/tags")
          return { tags: [{ tag: "favourites", count: 3 }] };
        return undefined;
      }),
    );
    expect(
      await screen.findByText(/No titles have the kids tag yet/, {}, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Suggest titles" })).toHaveAttribute(
      "href",
      "/libraries/41?suggest=1",
    );
  });
});
