import { act, render, waitFor } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import { LivePreview } from "../pages/livetv/LivePreview";
import type { Channel, PreviewSession } from "../pages/livetv/model";
const mocks = vi.hoisted(() => ({
  play: vi.fn(),
  stop: vi.fn(),
  destroy: vi.fn(),
  config: vi.fn(),
  on: vi.fn(),
  recover: vi.fn(),
  startLoad: vi.fn(),
}));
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
    static Events = { ERROR: "error", LEVEL_SWITCHED: "level" };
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
