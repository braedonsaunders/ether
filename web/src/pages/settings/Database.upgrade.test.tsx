import { screen, waitForElementToBeRemoved } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { databaseApi } from "../../lib/database";
import { renderApp } from "../../test/harness";
import { renderAppWith } from "../../test/routes";

it("disables the database maintenance task alongside Check again during an upgrade", async () => {
  renderApp("/maintenance/database", { upgradingDatabase: true, upgradeProgress: true });
  expect(
    await screen.findByText("About 45% complete · About 23 min left for this step"),
  ).toBeVisible();
  expect(await screen.findByRole("button", { name: "Check again" })).toBeDisabled();
  expect(await screen.findByRole("button", { name: "Run now" })).toBeDisabled();
});

it("offers database maintenance when there is no upgrade", async () => {
  renderApp("/maintenance/database");
  expect(await screen.findByRole("button", { name: "Run now" })).toBeEnabled();
  expect(screen.queryByText(/ran without a safety copy/)).toBeNull();
});

it("shows a measured safety-copy shortfall inline until the server clears it", async () => {
  let shortfall: number | undefined = 3 * 1024 ** 3;
  renderAppWith("/maintenance/database", (method, path) => {
    if (method === "GET" && path === "/status/database")
      return {
        value: {
          engine: "sqlite",
          clustered: false,
          safetyCopyShortfallBytes: shortfall,
        },
      };
  });
  const notice = await screen.findByText(
    "The last update ran without a safety copy because 3.0 GiB more free space was needed.",
  );
  expect(notice).toBeVisible();
  expect(screen.getByRole("button", { name: "Check again" })).toBeEnabled();
  expect(screen.queryByText("Finishing update")).toBeNull();
  expect(screen.queryByRole("dialog")).toBeNull();
  shortfall = undefined;
  await waitForElementToBeRemoved(notice, { timeout: 4000 });
});

it("refreshes the measured file size while upgrade work still defers the check", async () => {
  const load = databaseApi.status;
  const status = vi.spyOn(databaseApi, "status");
  status.mockImplementationOnce(async (signal) => ({
    ...(await load(signal)),
    sizeBytes: 12 * 2 ** 30,
  }));
  status.mockImplementation(async (signal) => ({
    ...(await load(signal)),
    sizeBytes: 9 * 2 ** 30,
  }));
  try {
    renderApp("/maintenance/database", { upgradingDatabase: true, upgradeProgress: true });
    expect(await screen.findByText("12.0 GiB")).toBeVisible();
    expect(await screen.findByText("9.0 GiB", {}, { timeout: 5000 })).toBeVisible();
    expect(screen.getByRole("button", { name: "Check again" })).toBeDisabled();
  } finally {
    status.mockRestore();
  }
});
