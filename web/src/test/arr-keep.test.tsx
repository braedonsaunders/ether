import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { calls, renderApp } from "./harness";

afterEach(cleanup);
beforeEach(() => void vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(() => void vi.useRealTimers());

/** The page asks again after a while. */
const later = () => act(() => vi.advanceTimersByTimeAsync(3000));

async function connection() {
  const { fake } = renderApp("/services");
  fireEvent.click(await screen.findByRole("link", { name: "Manage Radarr" }));
  const row = within(await screen.findByRole("region", { name: "Home server" }));
  const read = await row.findByRole("button", { name: "Read titles" });
  return { fake, row, read };
}

it("keeps what a connection has only after its summary was confirmed", async () => {
  const { fake, row, read } = await connection();
  fireEvent.click(read);
  expect(await row.findByText("Reading titles: 180 of 420")).toBeVisible();
  await later(); // still reading
  await later();
  const keep = await row.findByRole("button", { name: "Keep" });
  expect(calls(fake, "POST", "/keep/confirm")).toHaveLength(0);

  // What there is, what is left out, and what the person has to know of it.
  expect(row.getByText("Files to look for on your accounts").nextSibling).toHaveTextContent("371");
  expect(row.getByText(/Ether can't read the whole list of Offcloud/)).toBeVisible();
  expect(row.getByText(/^Switch Radarr off afterwards/)).toBeVisible();
  fireEvent.click(row.getByRole("button", { name: "Not recognized, or not all of it: 1" }));
  expect(row.getByText("Glass Harbour (2019)")).toBeVisible();

  fireEvent.click(row.getByRole("switch", { name: "Also get what is only on a disk" }));
  fireEvent.click(row.getByRole("button", { name: /Ultra-HD/ }));
  fireEvent.click(await screen.findByRole("option", { name: "4K" }));
  fireEvent.click(keep);
  expect(await row.findByText("420 titles still to do")).toBeVisible();
  expect(calls(fake, "POST", "/arr-integrations/").at(-1)?.body).toEqual({
    disk: true,
    profiles: { "1": "1080p", "2": "4K" },
  });
  // What it waits for, beside how many do.
  expect(row.getByText(/^3 titles are tried again later/)).toHaveTextContent(
    "Waiting for Real-Debrid, which can't be read now.",
  );
  expect(row.queryByText(/^No debrid account takes new torrents/)).toBeNull();
  await later();
  await later();
  expect(await row.findByRole("button", { name: "Read titles" })).toBeVisible();
});

it("can be stopped while it runs", async () => {
  const { fake, row, read } = await connection();
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  await later();
  await later();
  fireEvent.click(await row.findByRole("button", { name: "Keep" }));
  fireEvent.click(await row.findByRole("button", { name: "Stop" }));
  await waitFor(() => expect(calls(fake, "DELETE", "/arr-integrations/")).toHaveLength(1));
  expect(await row.findByRole("button", { name: "Read titles" })).toBeVisible();
});

it("says before and after the confirmation that no account takes what is missing", async () => {
  const { fake, row, read } = await connection();
  for (const p of fake.state.config.debrid?.providers ?? []) p.enabled = false;
  fireEvent.click(read);
  await row.findByText("Reading titles: 180 of 420");
  await later();
  await later();
  const keep = await row.findByRole("button", { name: "Keep" });
  expect(row.getByText(/^No debrid account takes new torrents/)).toBeVisible();
  fireEvent.click(keep);
  await row.findByText("420 titles still to do");
  expect(row.getByText(/^No debrid account takes new torrents/)).toBeVisible();
});
