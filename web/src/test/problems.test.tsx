import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import { healthVerdict } from "../components/HealthPill";
import { problemsHealth } from "../lib/health";
import type { Problem } from "../lib/problems";
import { decisionErrorSummary } from "../lib/quality-fallback";
import { setMockAgentEnabled } from "../mock/extend/agent";
import { calls, renderApp, settleUi } from "./harness";

afterEach(() => {
  setMockAgentEnabled(true);
});

const ago = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();

const outage: Problem = {
  id: 7,
  ref: "P-7",
  key: "sources|indexer-outage|NZBGeek",
  category: "sources",
  cause: "indexer-outage",
  subject: "NZBGeek",
  title: "Indexer NZBGeek is down",
  severity: "error",
  status: "open",
  count: 3,
  firstSeen: ago(30),
  lastSeen: ago(2),
  summary: "3 requests in a row failed",
  lastError: 'resolver: "Dune": not available yet',
  affected: { viewers: ["ann", "bob"], sources: ["NZBGeek"] },
};

const counts = { open: 0, critical: 0, error: 0, warning: 0, info: 0, muted: 0, recent: [] };

describe("Problems health row", () => {
  it("is green None when nothing is open", () => {
    const row = problemsHealth(counts)!;
    expect(row).toMatchObject({ level: "ok", statusLabel: "None", href: "/problems" });
    expect(healthVerdict([row]).label).toBe("All healthy");
  });

  it("is red with the count when an error is open, and the verdict says so", () => {
    const row = problemsHealth({ ...counts, open: 1, error: 1 })!;
    expect(row).toMatchObject({ level: "error", count: 1 });
    expect(healthVerdict([row]).label).not.toBe("All healthy");
    expect(healthVerdict([row]).level).toBe("error");
  });

  it("is amber when only warnings are open, and skips an older server", () => {
    expect(problemsHealth({ ...counts, open: 2, warning: 1, info: 1 })).toMatchObject({
      level: "warn",
      count: 2,
    });
    expect(problemsHealth(undefined)).toBeNull();
  });

  it("shows None on the Overview when nothing is open", async () => {
    renderApp("/", { problems: [] });
    await screen.findByRole("button", { name: "Server health: All healthy" });
    const health = screen.getByText("Health").closest("section")!;
    const row = within(health).getByRole("link", { name: "Problems" }).closest("li")!;
    expect(within(row).getByText("None")).toHaveClass("text-success");
    expect(screen.getByText("No open problems")).toBeInTheDocument();
  });

  it("shows the open count in red and stops saying All healthy", async () => {
    renderApp("/", { problems: [outage] });
    const pill = await screen.findByRole("button", { name: "Server health: 1 to fix" });
    expect(screen.queryByRole("button", { name: "Server health: All healthy" })).toBeNull();
    const attention = await screen.findByRole("region", { name: "Needs attention" });
    const row = within(attention).getByRole("link", { name: "Problems" }).closest("li")!;
    expect(within(row).getByText("1")).toHaveClass("text-danger");
    expect(within(row).getByRole("link", { name: "Problems" })).toHaveAttribute(
      "href",
      "/problems",
    );
    // The Overview card lists it, and the sidebar badge counts it.
    expect(screen.getByRole("link", { name: "Indexer NZBGeek is down" })).toHaveAttribute(
      "href",
      "/problems/P-7",
    );
    expect(screen.getAllByRole("status", { name: "1 open problem" }).length).toBeGreaterThan(0);
    // The header drawer lists the same row.
    fireEvent.click(pill);
    const detail = await screen.findByRole("dialog");
    expect(within(detail).getByText("1 open problem needs a look")).toBeInTheDocument();
  });
});

describe("Problems page", () => {
  it("lists open problems in plain words and filters them", async () => {
    const { fake } = renderApp("/problems", { problems: [outage] });
    const list = await screen.findByRole("list", { name: "Sources" });
    const row = within(list).getByRole("button", { name: /Indexer NZBGeek is down/ });
    expect(within(row).getByText(decisionErrorSummary(outage.lastError))).toBeInTheDocument();
    expect(within(row).getByText("Sources")).toBeInTheDocument();
    expect(within(row).getByText("3 times")).toBeInTheDocument();
    expect(within(row).getByText("2 viewers affected")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Bad releases" }));
    expect(await screen.findByText("Nothing matches these filters")).toBeInTheDocument();
    expect(calls(fake, "GET", "/problems/?status=open&category=reports").length).toBe(1);

    fireEvent.click(screen.getByRole("button", { name: "All" }));
    fireEvent.change(screen.getByRole("searchbox", { name: "Search problems" }), {
      target: { value: "nzbgeek" },
    });
    await waitFor(() =>
      expect(calls(fake, "GET", "/problems/?status=open&q=nzbgeek").length).toBe(1),
    );
    expect(await screen.findByRole("button", { name: /Indexer NZBGeek is down/ })).toBeVisible();
  });

  it("says when nothing is open", async () => {
    renderApp("/problems", { problems: [] });
    expect(await screen.findByText("No open problems")).toBeInTheDocument();
  });

  it("opens the detail with the timeline, raw error and fixes, and resolves it", async () => {
    const { fake } = renderApp("/problems/P-7", { problems: [outage] });
    const dialog = await screen.findByRole("dialog");
    await within(dialog).findByText("Ref P-7");
    expect(within(dialog).getByText("Happened 3 times", { exact: false })).toBeInTheDocument();
    expect(within(dialog).getByText("ann, bob")).toBeInTheDocument();
    const timeline = within(dialog).getByRole("region", { name: "Timeline" });
    expect(within(timeline).getByText("Happened")).toBeInTheDocument();
    const error = within(dialog).getByRole("region", { name: "Error" });
    expect(within(error).getByText('resolver: "Dune": not available yet')).toBeInTheDocument();
    expect(within(dialog).getByRole("link", { name: "Read the server logs around this time" }));

    fireEvent.click(within(dialog).getByRole("button", { name: /Mute/ }));
    await waitFor(() => expect(calls(fake, "POST", "/problems/P-7/status")).toHaveLength(1));
    expect(await within(dialog).findByRole("button", { name: /Reopen/ })).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: /Resolve/ }));
    await waitFor(() => expect(calls(fake, "POST", "/problems/P-7/status")).toHaveLength(2));
    expect(await within(dialog).findByRole("button", { name: /Reopen/ })).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: /Reopen/ }));
    await waitFor(() => expect(calls(fake, "POST", "/problems/P-7/status")).toHaveLength(3));
    const sent = calls(fake, "POST", "/problems/P-7/status").map((c) => c.body);
    expect(sent).toEqual([{ status: "muted" }, { status: "resolved" }, { status: "open" }]);
  });

  it("asks Ether with the server's redacted prompt", async () => {
    const { fake } = renderApp("/problems/P-7", { problems: [outage] });
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("button", { name: /Ask Ether/ }));
    await waitFor(() => expect(calls(fake, "POST", "/problems/P-7/ask")).toHaveLength(1));
    await settleUi(() => {
      const turns = calls(fake, "POST", "/agent/turn");
      expect(turns).toHaveLength(1);
      expect((turns[0]!.body as { prompt: string }).prompt).toContain("Ether problem P-7");
    });
  });

  it("points at the language model settings when Ask Ether is not set up", async () => {
    setMockAgentEnabled(false);
    const { fake } = renderApp("/problems/P-7", { problems: [outage] });
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(await within(dialog).findByRole("button", { name: /Ask Ether/ }));
    const link = await within(dialog).findByRole("link", { name: "Open Language model settings" });
    expect(link).toHaveAttribute("href", "/services/llm");
    // Nothing about the problem leaves the page until a model is connected.
    expect(calls(fake, "POST", "/problems/P-7/ask")).toHaveLength(0);
  });

  it("sends old Activity › Reports links to the reports on Problems", async () => {
    const { fake } = renderApp("/activity/reports");
    await screen.findByRole("heading", { name: "Problems" });
    await waitFor(() =>
      expect(calls(fake, "GET", "/problems/?status=open&category=reports").length).toBe(1),
    );
  });
});
