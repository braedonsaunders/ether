import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ArrKeep, type ArrKeepAnswer } from "../pages/settings/ArrKeep";
import { calls, renderApp } from "./harness";

afterEach(cleanup);
beforeEach(() => void vi.useFakeTimers({ shouldAdvanceTime: true }));
afterEach(() => void vi.useRealTimers());
afterEach(() => void vi.unstubAllGlobals());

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
  // Each title is in one number.
  const count = (label: string) => Number(row.getByText(label).nextSibling?.textContent);
  expect(
    ["Movies", "Unmonitored, kept only if found", "Unmonitored, nothing to look for"]
      .concat("Kept already, left as they are", "Not recognized")
      .reduce((sum, label) => sum + count(label), 0),
  ).toBe(420);
  expect(row.getByText(/^Switch Radarr off afterwards/)).toBeVisible();
  const profiles = within(row.getByRole("group", { name: "Quality profiles" }));
  expect(profiles.getByText(/^Playing goes by the profile of the library/)).toBeVisible();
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

/** An answer of the server in place of the mock's. */
const answers = (over: Partial<ArrKeepAnswer>): ArrKeepAnswer => ({
  state: "ready",
  titles: 1,
  read: 1,
  films: 1,
  shows: 0,
  unmonitored: 0,
  idle: 0,
  kept: 0,
  unrecognized: 0,
  episodes: 0,
  files: 1,
  disk: 0,
  unwanted: 0,
  unknown: 0,
  ...over,
});

function show(answer: ArrKeepAnswer, disabled = false) {
  vi.stubGlobal(
    "fetch",
    vi.fn(() => Promise.resolve(Response.json(answer))),
  );
  render(<ArrKeep connection="films" app="Radarr" disabled={disabled} />);
}

it("says what of the server could not be read", async () => {
  show(
    answers({
      historyCut: true,
      profiles: [{ id: 4, name: "", titles: 1 }],
      unknown: 1,
      leftOut: [{ name: "Harbour Lights", why: "unknown", episodes: ["S01E09"], of: 3 }],
    }),
  );
  expect(await screen.findByText(/^Radarr didn't answer for all of its history/)).toBeVisible();
  expect(screen.getByText(/^Profile 4/)).toBeVisible(); // its name is not known now
  expect(screen.getByRole("button", { name: "Cancel" })).toBeEnabled();
  fireEvent.click(screen.getByRole("button", { name: /^Not recognized, or not all of it/ }));
  expect(screen.getByText(/S01E09 \+2$/)).toBeVisible();
});

it("says that it reads the history once all titles are read", async () => {
  show(answers({ state: "reading" }));
  expect(await screen.findByText("Reading where the files came from")).toBeVisible();
});

it("can be ended while its connection is off, and does not begin then", async () => {
  show(answers({ state: "running" }), true);
  expect(await screen.findByRole("button", { name: "Stop" })).toBeEnabled();
  cleanup();
  show(answers({ state: "none" }), true);
  await act(() => vi.advanceTimersByTimeAsync(50));
  expect(screen.queryByRole("button")).toBeNull();
});
