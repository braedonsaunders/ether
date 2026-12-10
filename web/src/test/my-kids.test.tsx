import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { MyKids } from "../pages/me/MyKids";

const WAIT = { timeout: 4000 };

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

const KID = {
  id: 3,
  name: "The Kids",
  age: "family",
  rating: "PG",
  watch: WATCH,
  playing: [{ title: "Bluey - S01E02 - Hospital", state: "playing", app: "Jellyfin Web" }],
};

const POLICY = {
  id: 3,
  name: "The Kids",
  timezone: "UTC",
  allowedHours: false,
  policy: {
    dailyMinutesSchoolDay: 120,
    dailyMinutesWeekend: 180,
    weekend: "sat-sun",
    episodesInARow: 3,
    bedtime: { time: "20:30", weekendTime: "21:30", wakeTime: "06:00", timezone: "UTC" },
    stopAtBedtime: true,
    limitWarnings: [{ minutes: 10, text: "Time's up in {minutes} min" }],
    limitWarningsOff: false,
    bedtimeStopMessage: "BEDTIME",
    limitStopMessage: "Screen time is over for today",
    pausedStopMinutes: 15,
    kidsAge: "family",
    maxContentRating: "PG",
  },
};

type Call = { method: string; url: string; body: unknown; headers: Record<string, string> };

/** Stubs fetch with routes keyed "METHOD /path" under /ether/api/me/kids. */
function stub(routes: Record<string, unknown>) {
  const calls: Call[] = [];
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    const method = (init?.method ?? "GET").toUpperCase();
    const body = typeof init?.body === "string" ? JSON.parse(init.body) : null;
    calls.push({ method, url, body, headers: (init?.headers ?? {}) as Record<string, string> });
    const key = `${method} ${url.replace("/ether/api/me/kids", "")}`;
    if (!(key in routes)) {
      return new Response(
        JSON.stringify({ error: { code: "not_found", message: "No such kid." } }),
        {
          status: 404,
        },
      );
    }
    return new Response(JSON.stringify(routes[key]), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  return { fetchMock, calls };
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("My kids on /ether/me", () => {
  it("stays hidden for a viewer with no kids, or on an error", async () => {
    for (const routes of [{ "GET ": { kids: [] } }, {}]) {
      const { fetchMock } = stub(routes);
      const { container, unmount } = render(<MyKids token="viewer-token" />);
      await waitFor(() => expect(fetchMock).toHaveBeenCalled());
      await Promise.resolve();
      expect(container).toBeEmptyDOMElement();
      unmount();
      vi.unstubAllGlobals();
    }
  });

  it("shows a kid's day and what they're watching", async () => {
    const { calls } = stub({ "GET ": { kids: [KID] } });
    render(<MyKids token="viewer-token" />);
    expect(await screen.findByRole("heading", { name: "My kids" }, WAIT)).toBeInTheDocument();
    expect(screen.getByText("The Kids")).toBeInTheDocument();
    expect(screen.getByText("Ages 6–12")).toBeInTheDocument();
    expect(screen.getByText("1 of 3 episodes in a row.")).toBeInTheDocument();
    expect(screen.getByText("Watching now: Bluey - S01E02 - Hospital")).toBeInTheDocument();
    expect(calls[0]!.url).toBe("/ether/api/me/kids");
    expect(calls[0]!.headers.Authorization).toBe("Bearer viewer-token");
  });

  it("adds bonus time", async () => {
    const { calls } = stub({
      "GET ": { kids: [KID] },
      "POST /3/bonus": { ...WATCH, bonusMinutes: 30, leftSeconds: 3600 },
    });
    render(<MyKids token="viewer-token" />);
    fireEvent.click(await screen.findByRole("button", { name: /^Add 30.* for today$/ }, WAIT));
    await waitFor(() => {
      const bonus = calls.find((c) => c.method === "POST" && c.url.endsWith("/3/bonus"));
      expect(bonus?.body).toEqual({ minutes: 30 });
      expect(bonus?.headers["X-Ether-Request"]).toBe("1");
    }, WAIT);
    expect(await screen.findByText(/bonus time\./, {}, WAIT)).toBeInTheDocument();
  });

  it("sends a message, and stops with one", async () => {
    const { calls } = stub({
      "GET ": { kids: [KID] },
      "POST /3/message": { streams: 1, shown: 1, plex: 0, stopped: 1 },
    });
    render(<MyKids token="viewer-token" />);
    for (const [button, stop] of [
      ["Send", false],
      ["Stop with this message", true],
    ] as const) {
      fireEvent.click(await screen.findByRole("button", { name: "Send message" }, WAIT));
      const dialog = await screen.findByRole("dialog", {}, WAIT);
      fireEvent.change(within(dialog).getByLabelText("Message"), {
        target: { value: "Dinner is ready" },
      });
      fireEvent.click(within(dialog).getByRole("button", { name: button }));
      await waitFor(
        () =>
          expect(
            calls.filter((c) => c.method === "POST" && c.url.endsWith("/3/message")).at(-1)?.body,
          ).toEqual({ message: "Dinner is ready", stop }),
        WAIT,
      );
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull(), WAIT);
    }
  });

  it("changes a setting and saves only that field", async () => {
    const saved = {
      ...POLICY,
      policy: { ...POLICY.policy, dailyMinutesSchoolDay: 45 },
    };
    const { calls } = stub({
      "GET ": { kids: [KID] },
      "GET /3/policy": POLICY,
      "PUT /3/policy": saved,
    });
    render(<MyKids token="viewer-token" />);
    fireEvent.click(await screen.findByRole("button", { name: "Change settings" }, WAIT));
    const limit = await screen.findByRole(
      "spinbutton",
      { name: "Daily limit on school days" },
      WAIT,
    );
    expect(limit).toHaveValue(120);
    // Owner-only settings are not here.
    expect(screen.queryByRole("switch", { name: "Kids account" })).toBeNull();
    expect(screen.queryByText("Libraries this viewer can open")).toBeNull();
    expect(screen.getByLabelText("Bedtime on weekend nights")).toHaveValue("21:30");
    const save = screen.getByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    fireEvent.change(limit, { target: { value: "45" } });
    await waitFor(() => expect(save).toBeEnabled(), WAIT);
    fireEvent.click(save);
    await waitFor(
      () =>
        expect(calls.find((c) => c.method === "PUT" && c.url.endsWith("/3/policy"))?.body).toEqual({
          dailyMinutesSchoolDay: 45,
        }),
      WAIT,
    );
    await waitFor(() => expect(save).toBeDisabled(), WAIT);
  });
});
