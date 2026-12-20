import { describe, expect, it } from "vitest";
import { databaseHealth, usenetProblem } from "./health";

describe("usenetProblem timeout classification", () => {
  it("reports TCP dial timeouts as connection timeouts even when wrapped in nntp:", () => {
    expect(usenetProblem("backoff", "nntp: dial tcp 192.0.2.1:563: i/o timeout")).toBe(
      "Connection timed out. Check the host and port.",
    );
  });

  it("reports NNTP command read timeouts distinctly from TCP dial timeouts", () => {
    expect(
      usenetProblem("backoff", "nntp: read tcp 10.0.0.2:41234->192.0.2.1:563: i/o timeout"),
    ).toBe("Provider timed out responding to NNTP commands.");
    expect(usenetProblem("backoff", "stat pipeline timed out")).toBe(
      "Provider timed out responding to NNTP commands.",
    );
  });
});

describe("databaseHealth while an update finishes in the background", () => {
  it("says how far the update is on a database with nothing else to report", () => {
    expect(databaseHealth({ engine: "sqlite", upgrade: { steps: 12, done: 3 } })).toMatchObject({
      id: "database",
      level: "ok",
      statusLabel: "Finishing update · 3 of 12",
      href: "/maintenance/database",
    });
    expect(databaseHealth({ engine: "sqlite", upgrade: { steps: 0, done: 0 } })).toMatchObject({
      level: "ok",
      statusLabel: "Finishing update",
    });
  });

  it("keeps the line of a database that reports a problem", () => {
    const damaged = databaseHealth({
      engine: "sqlite",
      upgrade: { steps: 12, done: 3 },
      integrity: { ok: false, checked: new Date().toISOString(), findings: ["page 7"] },
    });
    expect(damaged?.level).toBe("error");
    expect(damaged?.statusLabel).toBeUndefined();
  });

  it("reports nothing once the update is finished and nothing was checked", () => {
    expect(databaseHealth({ engine: "sqlite" })).toBeNull();
  });
});
