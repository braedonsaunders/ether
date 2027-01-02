import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { PhonesIn4K } from "../pages/me/PhonesIn4K";

afterEach(() => vi.unstubAllGlobals());

const phone = { id: "phone-1", name: "My phone", app: "Plezy", allowed: false };

type State = { locked: boolean; downloadMaxHeight?: number; devices: (typeof phone)[] };

function stub(state: State, putStatus = 200) {
  const fetchMock = vi.fn(async (_url: string, init?: RequestInit) => {
    if (init?.method === "PUT") {
      if (putStatus !== 200) return new Response("{}", { status: putStatus });
      const { id, allowed } = JSON.parse(String(init.body));
      state = {
        ...state,
        devices: state.devices.map((d) => (d.id === id ? { ...d, allowed } : d)),
      };
    }
    return new Response(JSON.stringify(state));
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

it("allows 4K on one phone", async () => {
  const fetchMock = stub({ locked: false, devices: [phone] });
  render(<PhonesIn4K token="viewer" />);
  const toggle = await screen.findByRole("switch", { name: "Prefer 4K on My phone" });
  expect(toggle).not.toBeChecked();
  fireEvent.click(toggle);
  await waitFor(() => expect(screen.getByRole("switch")).toBeChecked());
  const put = fetchMock.mock.calls.find(([, init]) => init?.method === "PUT")!;
  expect(put[0]).toBe("/ether/api/me/devices/4k");
  expect(JSON.parse(String(put[1]!.body))).toEqual({ id: "phone-1", allowed: true });
});

it("shows the owner's lock", async () => {
  stub({ locked: true, devices: [{ ...phone, allowed: true }] });
  render(<PhonesIn4K token="viewer" />);
  const toggle = await screen.findByRole("switch");
  expect(toggle).toBeDisabled();
  expect(toggle).not.toBeChecked();
  expect(screen.getByText("The server owner turned this off.")).toBeInTheDocument();
});

it("keeps the old choice when saving fails", async () => {
  stub({ locked: false, devices: [phone] }, 500);
  render(<PhonesIn4K token="viewer" />);
  fireEvent.click(await screen.findByRole("switch"));
  expect(await screen.findByRole("alert")).toBeInTheDocument();
  expect(screen.getByRole("switch")).not.toBeChecked();
});

it("shows nothing without such a phone", async () => {
  const fetchMock = stub({ locked: false, devices: [] });
  const { container } = render(<PhonesIn4K token="viewer" />);
  await waitFor(() => expect(fetchMock).toHaveBeenCalled());
  expect(container).toBeEmptyDOMElement();
});

it("says when downloads have a lower limit", async () => {
  stub({ locked: false, downloadMaxHeight: 1080, devices: [phone] });
  render(<PhonesIn4K token="viewer" />);
  expect(
    await screen.findByText("This is for playing. Downloads stay at up to 1080p."),
  ).toBeInTheDocument();
});
