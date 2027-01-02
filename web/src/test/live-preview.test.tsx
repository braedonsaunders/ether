import { act, fireEvent, render, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError } from "../lib/api";
import { LivePreview } from "../pages/livetv/LivePreview";
import type { Channel, PreviewSession } from "../pages/livetv/model";
const mocks = vi.hoisted(() => ({
  startupStatus: vi.fn(),
  play: vi.fn(),
  stop: vi.fn(),
  destroy: vi.fn(),
  config: vi.fn(),
  on: vi.fn(),
  recover: vi.fn(),
  startLoad: vi.fn(),
}));
vi.mock("../lib/ops", () => ({ startupStatus: mocks.startupStatus }));
vi.mock("../pages/livetv/model", () => ({
  hueOf: () => 120,
  tv: { play: mocks.play, stopPreview: mocks.stop },
}));
vi.mock("hls.js", () => ({
  default: class {
    constructor(config: unknown) {
      mocks.config(config);
    }
    static isSupported() {
      return true;
    }
    static Events = {
      ERROR: "error",
      LEVEL_SWITCHED: "level",
      MANIFEST_PARSED: "parsed",
      LEVEL_LOADED: "playlist",
    };
    loadSource() {}
    attachMedia() {}
    on = mocks.on;
    recoverMediaError = mocks.recover;
    startLoad = mocks.startLoad;
    latestLevelDetails = { targetduration: 6 };
    destroy = mocks.destroy;
  },
}));
const channel = (id: string) => ({ id, name: id, number: "1" }) as Channel;
const session = (id: string) => ({ id, playlist: `sessions/${id}/index.m3u8` }) as PreviewSession;
beforeEach(() => {
  vi.clearAllMocks();
  mocks.startupStatus.mockReset().mockResolvedValue({ started: "boot-a" });
  mocks.play.mockReset();
  mocks.stop.mockReset();
  mocks.stop.mockResolvedValue({});
  vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue();
  vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
  vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
});
it("stops a late tune before tuning the next channel and viewer", async () => {
  let finish!: (s: PreviewSession) => void;
  mocks.play.mockReturnValueOnce(
    new Promise<PreviewSession>((resolve) => {
      finish = resolve;
    }),
  );
  mocks.play.mockResolvedValueOnce(session("b"));
  let stopped!: () => void;
  mocks.stop.mockReturnValueOnce(
    new Promise<void>((resolve) => {
      stopped = resolve;
    }),
  );
  const view = render(<LivePreview channel={channel("a")} onClose={() => {}} />);
  await waitFor(() =>
    expect(mocks.play).toHaveBeenCalledWith("a", undefined, false, false, undefined),
  );
  view.rerender(<LivePreview channel={channel("b")} viewer="2" onClose={() => {}} />);
  await act(async () => {
    finish(session("a"));
  });
  await waitFor(() => expect(mocks.stop).toHaveBeenCalledWith("a"));
  expect(mocks.play).toHaveBeenCalledTimes(1);
  await act(async () => {
    stopped();
  });
  await waitFor(() => expect(mocks.play).toHaveBeenCalledWith("b", "2", false, false, undefined));
  await waitFor(() => expect(HTMLMediaElement.prototype.play).toHaveBeenCalled());
  view.unmount();
  await waitFor(() => expect(mocks.stop).toHaveBeenCalledWith("b"));
  expect(mocks.destroy).toHaveBeenCalledTimes(1);
});

it("bounds cold manifest retries and refuses permanent HTTP errors", async () => {
  mocks.play.mockResolvedValue(session("a"));
  const view = render(<LivePreview channel={channel("a")} onClose={() => {}} />);
  await waitFor(() => expect(mocks.config).toHaveBeenCalled());
  const config = mocks.config.mock.calls[0]![0];
  const retry = config.manifestLoadPolicy.default.errorRetry;
  expect(retry.shouldRetry(retry, 0, false, { code: 503 })).toBe(true);
  expect(retry.shouldRetry(retry, 0, false, { code: 502 })).toBe(true);
  expect(retry.shouldRetry(retry, 0, true)).toBe(true);
  expect(retry.shouldRetry(retry, 0, false, { code: 403 })).toBe(false);
  expect(retry.shouldRetry(retry, 8, false, { code: 503 })).toBe(false);
  const clock = vi.spyOn(performance, "now").mockReturnValue(Infinity);
  expect(retry.shouldRetry(retry, 1, false, { code: 503 })).toBe(false);
  clock.mockRestore();
  view.unmount();
});

it("starts the decoder again past the place where it broke", async () => {
  mocks.play.mockResolvedValue(session("a"));
  const view = render(<LivePreview channel={channel("a")} onClose={() => {}} />);
  await waitFor(() => expect(mocks.on).toHaveBeenCalledWith("error", expect.any(Function)));
  const fail = mocks.on.mock.calls.find(([event]) => event === "error")![1];
  let at = 100;
  Object.defineProperty(document.querySelector("video")!, "currentTime", { get: () => at });
  // Starting anew leaves the element without a position.
  mocks.recover.mockImplementation(() => void (at = 0));
  const broken = () => act(() => fail("error", { fatal: true, details: "bufferAppendError" }));
  broken();
  expect(mocks.recover).toHaveBeenCalledTimes(1);
  expect(mocks.startLoad).toHaveBeenLastCalledWith(106);
  expect(view.queryByText(/Playback stopped/)).toBeNull();
  broken();
  expect(mocks.startLoad).toHaveBeenLastCalledWith(112);
  broken();
  broken();
  // Nothing played in between: the fourth time it says so and stops trying.
  expect(mocks.recover).toHaveBeenCalledTimes(3);
  expect(view.getByText(/Playback stopped \(bufferAppendError\)/)).toBeTruthy();
  view.unmount();
});

it("earns new recoveries once the picture has played again", async () => {
  mocks.play.mockResolvedValue(session("a"));
  const view = render(<LivePreview channel={channel("a")} onClose={() => {}} />);
  await waitFor(() => expect(mocks.on).toHaveBeenCalledWith("error", expect.any(Function)));
  const fail = mocks.on.mock.calls.find(([event]) => event === "error")![1];
  const video = document.querySelector("video")!;
  Object.defineProperty(video, "played", {
    value: { length: 1, start: () => 0, end: () => 60 },
  });
  for (let i = 0; i < 5; i++)
    act(() => fail("error", { fatal: true, details: "mediaSourceRequiresReset" }));
  expect(mocks.recover).toHaveBeenCalledTimes(5);
  view.unmount();
});

it("says at once that the browser cannot play the codecs", async () => {
  mocks.play.mockResolvedValue(session("a"));
  const view = render(<LivePreview channel={channel("a")} onClose={() => {}} />);
  await waitFor(() => expect(mocks.on).toHaveBeenCalledWith("error", expect.any(Function)));
  const fail = mocks.on.mock.calls.find(([event]) => event === "error")![1];
  act(() => fail("error", { fatal: true, details: "manifestIncompatibleCodecsError" }));
  expect(mocks.recover).not.toHaveBeenCalled();
  expect(view.getByText(/manifestIncompatibleCodecsError/)).toBeTruthy();
  view.unmount();
});

it("advertises HEVC only after the browser confirms MSE decoding", async () => {
  vi.stubGlobal("MediaSource", { isTypeSupported: vi.fn(() => true) });
  mocks.play.mockResolvedValueOnce(session("hevc"));
  const view = render(<LivePreview channel={channel("hevc")} onClose={() => {}} />);
  try {
    await waitFor(() =>
      expect(mocks.play).toHaveBeenCalledWith("hevc", undefined, true, true, undefined),
    );
  } finally {
    view.unmount();
    vi.unstubAllGlobals();
  }
});

it("frees the only line before a keyed guide preview opens its replacement", async () => {
  const previewStop = { current: null };
  const order: string[] = [];
  let release!: () => void;
  const closing = new Promise<void>((resolve) => {
    release = resolve;
  });
  mocks.play.mockImplementation(async (id: string) => {
    order.push("open " + id);
    return session(id);
  });
  mocks.stop.mockImplementation(async (id: string) => {
    await closing;
    order.push("free " + id);
  });
  const preview = (id: string) => (
    <LivePreview key={id} channel={channel(id)} previewStop={previewStop} onClose={() => {}} />
  );
  const view = render(preview("a"));
  await waitFor(() => expect(mocks.config).toHaveBeenCalled());
  view.rerender(preview("b"));
  await waitFor(() => expect(mocks.stop).toHaveBeenCalledWith("a"));
  await act(async () => release());
  await waitFor(() => expect(mocks.play).toHaveBeenCalledTimes(2));
  expect(order).toEqual(["open a", "free a", "open b"]);
  view.unmount();
});

it("retries a failed guide stop before tuning, separately from PIN challenges", async () => {
  const previewStop = { current: null };
  mocks.play.mockImplementation(async (id: string) => session(id));
  mocks.stop.mockRejectedValueOnce(new Error("proxy refused stop"));
  const preview = (id: string) => (
    <LivePreview key={id} channel={channel(id)} previewStop={previewStop} onClose={() => {}} />
  );
  const view = render(preview("a"));
  await waitFor(() => expect(mocks.config).toHaveBeenCalled());
  view.rerender(preview("b"));
  await waitFor(() => expect(mocks.stop).toHaveBeenCalledTimes(1));
  expect(mocks.play).toHaveBeenCalledTimes(1);
  await act(async () => view.getByText("Try again").click());
  await waitFor(() => expect(mocks.play).toHaveBeenCalledTimes(2));
  expect(mocks.stop.mock.calls.map(([id]) => id)).toEqual(["a", "a"]);
  view.unmount();
});

it("shows a bounded guide wait without granting another line on timeout", async () => {
  const previewStop = { current: null };
  const preview = (id: string) => (
    <LivePreview key={id} channel={channel(id)} previewStop={previewStop} onClose={() => {}} />
  );
  mocks.play.mockImplementation(async (id: string) => session(id));
  let finish!: () => void;
  mocks.stop.mockReturnValueOnce(
    new Promise<void>((resolve) => {
      finish = resolve;
    }),
  );
  const view = render(preview("a"));
  await waitFor(() => expect(mocks.config).toHaveBeenCalled());
  vi.useFakeTimers();
  try {
    view.rerender(preview("b"));
    await act(async () => vi.advanceTimersByTimeAsync(10_000));
    expect(view.getByText("Try again")).toBeInTheDocument();
    expect(mocks.play).toHaveBeenCalledTimes(1);
    await act(async () => finish());
    expect(mocks.play).toHaveBeenCalledTimes(1);
    await act(async () => view.getByText("Try again").click());
    expect(mocks.play).toHaveBeenCalledTimes(2);
  } finally {
    vi.useRealTimers();
    view.unmount();
  }
});

afterEach(() => {
  vi.useRealTimers();
});

async function openPreview() {
  mocks.play.mockResolvedValueOnce(session("old")).mockResolvedValue(session("new"));
  const view = render(
    <LivePreview
      channel={channel("a")}
      viewer="2"
      previewStop={{ current: null }}
      onClose={() => {}}
    />,
  );
  await waitFor(() => expect(mocks.on).toHaveBeenCalledWith("error", expect.any(Function)));
  vi.useFakeTimers();
  return view;
}

function networkFailure(code?: number, fatal = true, details = "levelLoadError") {
  const fail = mocks.on.mock.calls.filter(([event]) => event === "error").at(-1)![1];
  const response = code === undefined ? undefined : { code };
  const fire = () => act(() => fail("error", { fatal, type: "networkError", details, response }));
  fire();
  return fire;
}

const advance = (ms: number) => act(async () => vi.advanceTimersByTimeAsync(ms));

it("retunes a playing channel after a restart, waiting for the previous line to close", async () => {
  const view = await openPreview();
  const video = view.container.querySelector("video")!;
  fireEvent.playing(video);
  let finish!: () => void;
  mocks.stop.mockReturnValueOnce(
    new Promise<void>((resolve) => {
      finish = resolve;
    }),
  );
  networkFailure(503, false);
  const lost = networkFailure(404);
  lost();
  await advance(1000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(mocks.stop.mock.calls).toEqual([["old"]]);
  await act(async () => finish());
  expect(mocks.play).toHaveBeenCalledTimes(2);
  expect(mocks.play).toHaveBeenLastCalledWith("a", "2", false, false, undefined);
  fireEvent.playing(video);
  lost(); // A callback from the destroyed player must not stop its replacement.
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(2);
  expect(view.queryByText("Try again")).toBeNull();
  view.unmount();
  await advance(0);
  expect(mocks.stop.mock.calls).toEqual([["old"], ["new"]]);
});

it("backs off through a failed stop, a failed tune and an unavailable replacement playlist", async () => {
  const view = await openPreview();
  const video = view.container.querySelector("video")!;
  fireEvent.playing(video);
  mocks.stop.mockRejectedValueOnce(new ApiError(0, "network", "offline"));
  mocks.play.mockRejectedValueOnce(new ApiError(503, "http", "starting"));
  networkFailure();
  await advance(999);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  await advance(1);
  expect(mocks.stop.mock.calls).toEqual([["old"], ["old"]]);
  expect(mocks.play).toHaveBeenCalledTimes(2);
  await advance(1999);
  expect(mocks.play).toHaveBeenCalledTimes(2);
  await advance(1);
  expect(mocks.config).toHaveBeenCalledTimes(2);
  networkFailure(502);
  await advance(3999);
  expect(mocks.play).toHaveBeenCalledTimes(3);
  await advance(1);
  expect(mocks.play).toHaveBeenCalledTimes(4);
  fireEvent.playing(video);
  networkFailure(503);
  await advance(1000);
  expect(mocks.play).toHaveBeenCalledTimes(5);
  view.unmount();
});

it("ends automatic tuning after two minutes and still lets the viewer try again", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  mocks.play.mockRejectedValue(new ApiError(0, "network", "offline"));
  networkFailure(503);
  await advance(119_999);
  expect(view.queryByText("Try again")).toBeNull();
  await advance(1);
  const tries = mocks.play.mock.calls.length;
  expect(tries).toBe(11); // Initial tune, then 1, 3, 7, 15, 30, …, 105 seconds.
  await advance(60_000);
  expect(mocks.play).toHaveBeenCalledTimes(tries);
  mocks.play.mockResolvedValueOnce(session("manual"));
  await act(async () => view.getByText("Try again").click());
  expect(mocks.play).toHaveBeenCalledTimes(tries + 1);
  view.unmount();
});

it("does not retune an unplayed manifest or an access refusal", async () => {
  const view = await openPreview();
  act(() => mocks.on.mock.calls.find(([event]) => event === "parsed")![1]());
  networkFailure(404);
  expect(view.getByText("The stream returned HTTP 404.")).toBeInTheDocument();
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  await act(async () => view.getByText("Try again").click());
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(403);
  expect(view.getByText("The stream returned HTTP 403.")).toBeInTheDocument();
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(2);
  view.unmount();
});

it("cancels a pending retune on close", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(502);
  view.unmount();
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(mocks.stop.mock.calls).toEqual([["old"]]);
});

it("closes a replacement session that arrives after the recovery deadline", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  let finish!: (s: PreviewSession) => void;
  mocks.play.mockReturnValueOnce(
    new Promise<PreviewSession>((resolve) => {
      finish = resolve;
    }),
  );
  networkFailure(503);
  await advance(120_000);
  expect(view.getByText("Try again")).toBeInTheDocument();
  await act(async () => finish(session("late")));
  expect(mocks.stop.mock.calls).toEqual([["old"], ["late"]]);
  expect(mocks.config).toHaveBeenCalledTimes(1);
  view.unmount();
});

it("does not reopen a line after leaving the page during a restart", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(502);
  act(() => {
    window.dispatchEvent(new Event("pagehide"));
  });
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(mocks.stop.mock.calls).toEqual([["old"]]);
  view.unmount();
});

it("respects an owner Stop or a reclaimed line when the same server returns 404", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(404);
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(view.getByText("The stream returned HTTP 404.")).toBeInTheDocument();
  await act(async () => view.getByText("Try again").click());
  expect(mocks.play).toHaveBeenCalledTimes(2);
  view.unmount();
});

it("respects Stop even if a balancer routes status requests to different servers", async () => {
  mocks.startupStatus.mockResolvedValueOnce({ started: "boot-a" }).mockResolvedValueOnce({
    started: "boot-b",
  });
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(404);
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(mocks.startupStatus).not.toHaveBeenCalled();
  expect(view.getByText("Try again")).toBeInTheDocument();
  view.unmount();
});

it.each([0, 502, 503, undefined])("remembers a nonfatal outage (%s) before a 404", async (code) => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(code, false, code === undefined ? "levelLoadTimeOut" : "levelLoadError");
  await advance(1000);
  expect(mocks.stop).not.toHaveBeenCalled();
  networkFailure(404);
  await advance(1000);
  expect(mocks.play).toHaveBeenCalledTimes(2);
  view.unmount();
});

it("forgets an outage once the playlist reloads and respects a later Stop", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(502, false);
  act(() => mocks.on.mock.calls.find(([event]) => event === "playlist")![1]());
  networkFailure(404);
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(view.getByText("Try again")).toBeInTheDocument();
  view.unmount();
});

function restorePage() {
  act(() => {
    window.dispatchEvent(new PageTransitionEvent("pagehide", { persisted: true }));
    window.dispatchEvent(new PageTransitionEvent("pageshow", { persisted: true }));
  });
}

it("resumes a cached page once the old line is released", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  let finish!: () => void;
  mocks.stop.mockReturnValueOnce(
    new Promise<void>((resolve) => {
      finish = resolve;
    }),
  );
  restorePage();
  await advance(0);
  expect(mocks.stop.mock.calls).toEqual([["old"]]);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  await act(async () => finish());
  expect(mocks.play).toHaveBeenCalledTimes(2);
  view.unmount();
  await advance(0);
  expect(mocks.stop.mock.calls).toEqual([["old"], ["new"]]);
});

it("leaves a stopped preview stopped when restoring a cached page", async () => {
  const view = await openPreview();
  fireEvent.playing(view.container.querySelector("video")!);
  networkFailure(404);
  await advance(0);
  restorePage();
  await advance(120_000);
  expect(mocks.play).toHaveBeenCalledTimes(1);
  expect(view.getByText("Try again")).toBeInTheDocument();
  view.unmount();
});
