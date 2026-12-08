import { act, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { normalizeSessions, type NowPlaying as Stream } from "../lib/health";
import { advanceSessionProgress, MAX_LIVE_ADVANCE_MS } from "../lib/sessions";
import { NowPlaying } from "../pages/activity/NowPlaying";
import { renderApp } from "./harness";

afterEach(() => {
  vi.useRealTimers();
  localStorage.removeItem("ether.activity.nowView");
});

describe.each([
  ["overview", "/", "cards"],
  ["activity cards", "/activity", "cards"],
  ["activity list", "/activity", "list"],
])("Live playback on %s", (_name, path, view) => {
  it.each([undefined, 30000])("shows live status with position %s", async (position) => {
    localStorage.setItem("ether.activity.nowView", view);
    renderApp(path, {}, (fake) => {
      const original = fake.fetch;
      fake.fetch = async (input, init) => {
        const res = await original(input, init);
        const dashboard = String(input).endsWith("/dashboard");
        const sessions = String(input).endsWith("/status/sessions");
        if (!dashboard && !sessions) return res;
        const body = await res.json();
        for (const s of dashboard ? body.sections.sessions : body.value) {
          s.liveChannel = {};
          s.viewOffset = position;
          s.Info.duration = 60e9;
          s.BufferedUntil = 45e9;
        }
        return new Response(JSON.stringify(body), { status: 200 });
      };
    });
    const live = await screen.findByText("Live", { selector: "p" }, { timeout: 4000 });
    const stream = live.closest<HTMLElement>("article, li")!;
    expect(within(stream).queryByText("Waiting for playback position")).not.toBeInTheDocument();
    expect(
      within(stream).queryByText(/% watched|% buffered|\d+:\d+ of \d+:\d+/),
    ).not.toBeInTheDocument();
    expect(within(stream).queryByRole("meter")).not.toBeInTheDocument();
  });
});

it("keeps VOD progress in the activity list", async () => {
  localStorage.setItem("ether.activity.nowView", "list");
  renderApp("/activity", {}, (fake) => {
    const original = fake.fetch;
    fake.fetch = async (input, init) => {
      const res = await original(input, init);
      if (!String(input).endsWith("/status/sessions")) return res;
      const body = await res.json();
      for (const s of body.value) {
        s.viewOffset = 30000;
        s.Info.duration = 60e9;
        s.BufferedUntil = 45e9;
      }
      return new Response(JSON.stringify(body), { status: 200 });
    };
  });
  expect(
    await screen.findByText("50% watched · 75% buffered", {}, { timeout: 4000 }),
  ).toBeInTheDocument();
});

function sampleVodSession(overrides: Record<string, unknown> = {}): Stream {
  return normalizeSessions([
    {
      ID: "s1",
      Key: "1001",
      TitleName: "Sample Film",
      Username: "Viewer",
      Client: { deviceName: "TV", product: "Vela", protocol: "vela" },
      Decision: "directplay",
      viewOffset: 30_000,
      Info: { duration: 60e9 },
      BufferedUntil: 45e9,
      liveness: "playing",
      ...overrides,
    },
  ])[0]!;
}

describe("advanceSessionProgress", () => {
  it("caps extrapolation at MAX_LIVE_ADVANCE_MS and clamps to durationMs", () => {
    const playing = sampleVodSession();
    const capped = advanceSessionProgress(
      playing,
      { reportedProgress: 0.5, observedAt: 1_000 },
      1_000 + MAX_LIVE_ADVANCE_MS + 25_000,
    );
    expect(capped.progress).toBeCloseTo(1, 5);

    const longMovie = sampleVodSession({ viewOffset: 30_000, Info: { duration: 3_600e9 } });
    const bounded = advanceSessionProgress(
      longMovie,
      { reportedProgress: longMovie.progress!, observedAt: 1_000 },
      1_000 + MAX_LIVE_ADVANCE_MS + 20_000,
    );
    expect(Math.round(bounded.progress! * longMovie.durationMs)).toBe(30_000 + MAX_LIVE_ADVANCE_MS);
  });

  it("does not advance paused or live sessions", () => {
    const paused = sampleVodSession({ liveness: "paused", viewerState: "paused" });
    expect(
      advanceSessionProgress(paused, { reportedProgress: 0.5, observedAt: 1_000 }, 6_000),
    ).toBe(paused);

    const live = sampleVodSession({ liveChannel: {} });
    expect(advanceSessionProgress(live, { reportedProgress: 0.5, observedAt: 1_000 }, 6_000)).toBe(
      live,
    );
  });
});

describe("Activity live progress clock", () => {
  it("ticks VOD playback every second, keeps anchor across identical polls, and snaps on seek", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-08T18:00:00Z"));
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({}), { status: 200 })),
    );

    const makeState = (s: Stream) => ({
      data: [s],
      error: null,
      loading: false,
      reload: vi.fn(async () => {}),
      setData: vi.fn(),
    });

    const { rerender } = render(
      <MemoryRouter>
        <NowPlaying state={makeState(sampleVodSession())} protocol="" view="cards" />
      </MemoryRouter>,
    );

    expect(screen.getByText("0:30 of 1:00")).toBeInTheDocument();

    act(() => {
      vi.advanceTimersByTime(5_000);
    });
    expect(screen.getByText("0:35 of 1:00")).toBeInTheDocument();

    // A poll arriving with the same server viewOffset must not jump backwards.
    rerender(
      <MemoryRouter>
        <NowPlaying
          state={makeState(sampleVodSession({ viewOffset: 30_000 }))}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );
    expect(screen.getByText("0:35 of 1:00")).toBeInTheDocument();

    act(() => {
      vi.advanceTimersByTime(1_000);
    });
    expect(screen.getByText("0:36 of 1:00")).toBeInTheDocument();

    // A fresh position (client timeline update or seek) snaps cleanly to the reported value.
    rerender(
      <MemoryRouter>
        <NowPlaying
          state={makeState(sampleVodSession({ viewOffset: 45_000 }))}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );
    expect(screen.getByText("0:45 of 1:00")).toBeInTheDocument();
  });

  it("keeps paused sessions frozen on /activity", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-12-08T18:00:00Z"));
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response(JSON.stringify({}), { status: 200 })),
    );

    render(
      <MemoryRouter>
        <NowPlaying
          state={{
            data: [sampleVodSession({ liveness: "paused", viewerState: "paused" })],
            error: null,
            loading: false,
            reload: vi.fn(async () => {}),
            setData: vi.fn(),
          }}
          protocol=""
          view="cards"
        />
      </MemoryRouter>,
    );

    expect(screen.getByText("0:30 of 1:00")).toBeInTheDocument();
    act(() => {
      vi.advanceTimersByTime(5_000);
    });
    expect(screen.getByText("0:30 of 1:00")).toBeInTheDocument();
  });
});
