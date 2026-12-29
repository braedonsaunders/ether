import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { MyRequests, useMyRequests } from "../pages/me/MyRequests";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function Own() {
  const requests = useMyRequests("grant");
  return requests.length ? <MyRequests requests={requests} /> : null;
}

const show = (answer: () => Response) => {
  const fetch = vi.fn(async () => answer());
  vi.stubGlobal("fetch", fetch);
  const view = render(<Own />);
  return { ...view, fetch };
};
const row = (over: object) => ({ key: "1", title: "Film", state: "open", ...over });

it("says what became of each, with nothing to press", async () => {
  const { fetch } = show(() =>
    Response.json({
      requests: [
        row({ key: "1", title: "One", year: 2021 }),
        row({ key: "2", title: "Two", state: "approved" }),
        row({ key: "3", title: "Three", state: "here" }),
        row({ key: "4", title: "Four", state: "declined", word: "too long" }),
      ],
    }),
  );
  await screen.findByText("What you asked for");
  expect(screen.getAllByRole("listitem").map((li) => li.textContent)).toEqual([
    "One (2021)Asked",
    "TwoYes",
    "ThreeYes, and it is there",
    "FourNo · too long",
  ]);
  expect(screen.queryAllByRole("button")).toEqual([]);
  expect(fetch).toHaveBeenCalledWith(
    "/ether/api/me/requests",
    expect.objectContaining({ headers: { Authorization: "Bearer grant" } }),
  );
});

it.each([
  ["none", () => Response.json({ requests: [] })],
  ["an older server", () => new Response("", { status: 404 })],
  ["something else", () => Response.json({ requests: [null, { key: 1 }] })],
])("shows nothing for %s", async (_, answer) => {
  const response = answer();
  const { container } = show(() => response);
  // Its body is read, or it is known to be of no use, before the page has anything to show.
  await waitFor(() => expect(response.bodyUsed || !response.ok).toBe(true));
  await act(async () => {});
  expect(container).toBeEmptyDOMElement();
});
