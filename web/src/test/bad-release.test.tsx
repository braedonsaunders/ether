import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { normalizeSessions } from "../lib/health";
import { PlayHistory } from "../pages/activity/History";
import { NowPlaying } from "../pages/activity/NowPlaying";
import { Reports, type ReleaseReportsPage } from "../pages/activity/Reports";
import type { Play } from "../pages/activity/types";
import { ReportProblem } from "../pages/me/ReportProblem";

const toast = vi.hoisted(() => ({
  success: vi.fn(),
  error: vi.fn(),
  warning: vi.fn(),
  info: vi.fn(),
}));
vi.mock("@braedonsaunders/appkit-ui", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@braedonsaunders/appkit-ui")>()),
  toast,
}));

type Call = { url: string; init: RequestInit };

function stubFetch(routes: Record<string, unknown>) {
  const calls: Call[] = [];
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init: RequestInit = {}) => {
    const url = String(input);
    calls.push({ url, init });
    const key = `${init.method ?? "GET"} ${url}`;
    const body = key in routes ? routes[key] : {};
    return new Response(JSON.stringify(body), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  });
  vi.stubGlobal("fetch", fetchMock);
  return calls;
}

function posted(calls: Call[], url: string): unknown {
  const call = calls.find((c) => c.url === url && c.init.method === "POST");
  return call ? JSON.parse(String(call.init.body)) : undefined;
}

afterEach(() => {
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  localStorage.removeItem("ether.activity.nowView");
});

function state<T>(data: T) {
  return { data, error: null, loading: false, reload: vi.fn(async () => {}), setData: vi.fn() };
}

function session(release: Record<string, unknown> | null) {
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
      liveness: "playing",
      ...(release ? { Resolution: { release } } : {}),
    },
  ])[0]!;
}

const BLOCK = "/ether/api/bad-releases/block";

describe.each(["cards", "list"] as const)("Bad release on Now playing (%s)", (view) => {
  it("blocks the stream's release with the chosen reason", async () => {
    const calls = stubFetch({
      [`POST ${BLOCK}`]: {
        releaseId: "rel-1",
        switched: 1,
        keptCannotSwitch: 0,
        keptNoAlternate: 0,
        switching: 0,
        reportsClosed: 0,
      },
    });
    const s = state([session({ id: "rel-1", name: "Sample.Film.2024.1080p" })]);
    render(
      <MemoryRouter>
        <NowPlaying state={s} protocol="" view={view} />
      </MemoryRouter>,
    );
    fireEvent.click(screen.getByRole("button", { name: /Bad release/ }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getAllByText("Sample.Film.2024.1080p").length).toBeGreaterThan(0);
    expect(
      within(dialog).getByText("Viewers on this release switch to another version."),
    ).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("radio", { name: "Out of sync" }));
    fireEvent.change(within(dialog).getByRole("textbox"), {
      target: { value: "  Audio is 2s late " },
    });
    fireEvent.click(within(dialog).getByRole("button", { name: /Block and find another/ }));
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    expect(posted(calls, BLOCK)).toEqual({
      releaseId: "rel-1",
      reason: "out_of_sync",
      note: "Audio is 2s late",
      releaseName: "Sample.Film.2024.1080p",
      title: "Sample Film",
      ratingKey: 1001,
    });
    expect(toast.success).toHaveBeenCalledWith("Release blocked", {
      description: "1 stream switched to another version.",
    });
    expect(s.reload).toHaveBeenCalled();
  });

  it("has no button when the release is unknown", () => {
    stubFetch({});
    render(
      <MemoryRouter>
        <NowPlaying state={state([session(null)])} protocol="" view={view} />
      </MemoryRouter>,
    );
    expect(screen.getByRole("button", { name: /Stop stream/ })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Bad release/ })).not.toBeInTheDocument();
  });
});

function play(overrides: Partial<Play>): Play {
  return {
    id: "p1",
    userId: 5,
    ratingKey: 603,
    username: "ann",
    title: "The Signal",
    device: "TV",
    platform: "Android",
    decision: "directplay",
    started: 1_765_000_000,
    ended: 1_765_003_600,
    bytes: 0,
    watchedMs: 3_600_000,
    completed: true,
    failovers: 0,
    error: "",
    ...overrides,
  };
}

describe("Bad release on History", () => {
  it("offers the button on plays with a known release and says who keeps playing", async () => {
    const calls = stubFetch({
      [`POST ${BLOCK}`]: {
        releaseId: "relA",
        switched: 1,
        keptCannotSwitch: 1,
        keptNoAlternate: 0,
        switching: 0,
        reportsClosed: 0,
      },
    });
    render(
      <MemoryRouter>
        <PlayHistory
          history={[
            play({ id: "p1", releaseId: "relA", releaseName: "The.Signal.1999" }),
            play({ id: "p2", title: "Old Play" }),
          ]}
          summary={undefined}
          error={null}
          onRetry={() => {}}
        />
      </MemoryRouter>,
    );
    const buttons = screen.getAllByRole("button", { name: /Bad release/ });
    expect(buttons).toHaveLength(1);
    fireEvent.click(buttons[0]!);
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("button", { name: /Block and find another/ }));
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    expect(posted(calls, BLOCK)).toEqual({
      releaseId: "relA",
      reason: "",
      note: "",
      releaseName: "The.Signal.1999",
      title: "The Signal",
      ratingKey: 603,
    });
    expect(toast.success).toHaveBeenCalledWith("Release blocked", {
      description:
        "1 stream switched to another version. 1 stream keeps playing because its app can't switch mid-play; it gets another version next time.",
    });
  });
});

describe("Report a problem on /me", () => {
  it("lists recent plays and sends a report with a reason and note", async () => {
    const calls = stubFetch({
      "GET /ether/api/me/reports": {
        plays: [
          {
            playId: "p1",
            title: "The Signal",
            started: 1_765_000_000,
            releaseName: "Rel.A",
            reported: false,
          },
          { playId: "p2", title: "Old Show", started: 1_764_000_000, reported: true },
        ],
      },
      "POST /ether/api/me/reports": { reported: true, playId: "p1" },
    });
    render(<ReportProblem token="viewer-token" />);
    expect(await screen.findByText("Report a problem")).toBeInTheDocument();
    expect(
      screen.getByText(
        "The server owner checks reports. Reporting doesn't change anything by itself.",
      ),
    ).toBeInTheDocument();
    expect(screen.getByText("Reported")).toBeInTheDocument();
    const reportButtons = screen.getAllByRole("button", { name: /^Report$/ });
    expect(reportButtons).toHaveLength(1);
    fireEvent.click(reportButtons[0]!);
    const dialog = await screen.findByRole("dialog");
    const send = within(dialog).getByRole("button", { name: "Send report" });
    expect(send).toBeDisabled();
    fireEvent.click(within(dialog).getByRole("radio", { name: "Fake" }));
    fireEvent.change(within(dialog).getByRole("textbox"), { target: { value: "Only a trailer" } });
    fireEvent.click(send);
    await waitFor(() => expect(toast.success).toHaveBeenCalled());
    const call = calls.find((c) => c.init.method === "POST")!;
    expect(call.url).toBe("/ether/api/me/reports");
    const headers = call.init.headers as Record<string, string>;
    expect(headers.Authorization).toBe("Bearer viewer-token");
    expect(headers["X-Ether-Request"]).toBe("1");
    expect(JSON.parse(String(call.init.body))).toEqual({
      playId: "p1",
      reason: "fake",
      note: "Only a trailer",
    });
  });
});

describe("Activity › Reports", () => {
  const page: ReleaseReportsPage = {
    open: 1,
    groups: [
      {
        releaseId: "relA",
        releaseName: "The.Signal.1999",
        ratingKey: 603,
        title: "The Signal",
        count: 2,
        latest: "2026-12-10T10:00:00Z",
        reports: [
          {
            id: 2,
            userId: 6,
            username: "bob",
            releaseId: "relA",
            releaseName: "The.Signal.1999",
            title: "The Signal",
            reason: "out_of_sync",
            createdAt: "2026-12-10T10:00:00Z",
          },
          {
            id: 1,
            userId: 5,
            username: "ann",
            releaseId: "relA",
            releaseName: "The.Signal.1999",
            title: "The Signal",
            reason: "fake",
            note: "Only a trailer",
            createdAt: "2026-12-10T09:00:00Z",
          },
        ],
      },
    ],
  };

  it("groups reports of one release and dismisses them", async () => {
    const calls = stubFetch({ "POST /ether/api/bad-releases/reports/dismiss": { dismissed: 2 } });
    const s = state(page);
    const changed = vi.fn();
    render(<Reports state={s} onChanged={changed} />);
    expect(screen.getByText("2 reports")).toBeInTheDocument();
    expect(screen.getByText("bob")).toBeInTheDocument();
    expect(screen.getByText("“Only a trailer”")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Dismiss/ }));
    await waitFor(() => expect(changed).toHaveBeenCalled());
    expect(posted(calls, "/ether/api/bad-releases/reports/dismiss")).toEqual({ releaseId: "relA" });
    expect(s.reload).toHaveBeenCalled();
  });

  it("blocks the release and finds another", async () => {
    const calls = stubFetch({
      [`POST ${BLOCK}`]: {
        releaseId: "relA",
        switched: 0,
        keptCannotSwitch: 0,
        keptNoAlternate: 1,
        switching: 0,
        reportsClosed: 2,
      },
    });
    const changed = vi.fn();
    render(<Reports state={state(page)} onChanged={changed} />);
    fireEvent.click(screen.getByRole("button", { name: /Block and find another/ }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("radio", { name: "Fake" }));
    fireEvent.click(within(dialog).getByRole("button", { name: /Block and find another/ }));
    await waitFor(() => expect(changed).toHaveBeenCalled());
    expect(posted(calls, BLOCK)).toMatchObject({
      releaseId: "relA",
      reason: "fake",
      ratingKey: 603,
    });
    expect(toast.success).toHaveBeenCalledWith("Release blocked", {
      description: "No other version yet, so 1 stream keeps playing.",
    });
  });

  it("says when nothing is open", () => {
    stubFetch({});
    render(<Reports state={state({ open: 0, groups: [] })} onChanged={() => {}} />);
    expect(screen.getByText("No open reports")).toBeInTheDocument();
  });
});
