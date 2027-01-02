import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { beforeAll, describe, expect, it, vi } from "vitest";
import { calls, renderApp } from "./harness";

beforeAll(async () => {
  await import("../pages/sources/Sources");
});

const WAIT = { timeout: 15_000 };

async function choose(drawer: HTMLElement, option: string, field = "Media delivery") {
  fireEvent.click(await within(drawer).findByRole("button", { name: field }, WAIT));
  fireEvent.click(await screen.findByRole("option", { name: option }));
}

function guarded() {
  return !window.dispatchEvent(new Event("beforeunload", { cancelable: true }));
}

describe("delivery for one debrid service", () => {
  it.each(["Cancel", "Close"])("discards the draft on %s without writing", async (action) => {
    const { fake } = renderApp("/sources/debrid?provider=0");
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    expect(guarded()).toBe(false);
    await choose(drawer, "Auto");
    expect(guarded()).toBe(true);
    fireEvent.click(within(drawer).getByRole("button", { name: action }));
    await waitFor(() => expect(drawer).not.toBeInTheDocument(), WAIT);
    expect(guarded()).toBe(false);
    expect(calls(fake, "PUT", "/config/")).toHaveLength(0);
    fireEvent.click(screen.getByRole("button", { name: "Edit Real-Debrid" }));
    expect(await screen.findByRole("button", { name: "Media delivery" }, WAIT)).toHaveTextContent(
      "Relay through Ether",
    );
  });

  it("writes the choice once on Save, preserving changes made elsewhere after the pick", async () => {
    const { fake } = renderApp("/sources/debrid?provider=0");
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    const choice = await within(drawer).findByRole("button", { name: "Media delivery" }, WAIT);
    // Nothing saved is Relay: the server's setting does not cover Real-Debrid.
    expect(choice).toHaveTextContent("Relay through Ether");
    expect(within(drawer).getByRole("button", { name: "About Media delivery" })).toBeVisible();
    fireEvent.click(choice);
    expect(screen.queryByRole("option", { name: "Like the server" })).toBeNull();
    fireEvent.click(await screen.findByRole("option", { name: "Redirect to the source" }));
    expect(choice).toHaveTextContent("Redirect to the source");
    expect(calls(fake, "PUT", "/config/")).toHaveLength(0);
    fake.state.config.server.mediaDeliveryProviders = { premiumize: "auto" };
    fake.state.config.server.homeNetworks = ["192.0.2.1"];
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(drawer).not.toBeInTheDocument(), WAIT);
    expect(calls(fake, "PUT", "/config/server")).toHaveLength(1);
    expect(fake.state.config.server.mediaDeliveryProviders).toEqual({
      premiumize: "auto",
      realdebrid: "redirect",
    });
    expect(fake.state.config.server.homeNetworks).toEqual(["192.0.2.1"]);
    expect(guarded()).toBe(false);
  });

  it("deletes the entry when Relay is chosen", async () => {
    const { fake } = renderApp("/sources/debrid?provider=0", {}, (fake) => {
      fake.state.config.server.mediaDeliveryProviders = { realdebrid: "auto" };
    });
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    const choice = await within(drawer).findByRole("button", { name: "Media delivery" }, WAIT);
    fireEvent.click(choice);
    fireEvent.click(await screen.findByRole("option", { name: "Relay through Ether" }));
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(drawer).not.toBeInTheDocument(), WAIT);
    expect(fake.state.config.server.mediaDeliveryProviders).toEqual({});
  });

  it("does not overwrite another change when the pick is reverted", async () => {
    const { fake } = renderApp("/sources/debrid?provider=0");
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    await choose(drawer, "Auto");
    await choose(drawer, "Relay through Ether");
    expect(guarded()).toBe(false);
    fake.state.config.server.mediaDeliveryProviders = { realdebrid: "redirect" };
    fireEvent.change(within(drawer).getByLabelText("Name"), { target: { value: "Changed" } });
    expect(guarded()).toBe(true);
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(drawer).not.toBeInTheDocument(), WAIT);
    expect(calls(fake, "PUT", "/config/server")).toHaveLength(0);
    expect(fake.state.config.debrid!.providers![0]!.name).toBe("Changed");
  });

  it("keeps a new account after delivery fails and retries only its current service", async () => {
    const { fake } = renderApp("/sources/debrid");
    fireEvent.click(await screen.findByRole("button", { name: "Add a debrid service" }, WAIT));
    const drawer = await screen.findByRole("dialog", { name: "New debrid provider" }, WAIT);
    await choose(drawer, "Auto");
    await choose(drawer, "AllDebrid", "Service");
    const choice = within(drawer).getByRole("button", { name: "Media delivery" });
    expect(choice).toHaveTextContent("Relay through Ether");
    await choose(drawer, "Redirect to the source");
    fireEvent.change(within(drawer).getByLabelText("API key"), { target: { value: "key" } });
    vi.mocked(fetch).mockImplementation((input, init) => {
      if (String(input).endsWith("/config/server") && init?.method === "PUT")
        return Promise.resolve(Response.json({ error: "Write failed" }, { status: 500 }));
      return fake.fetch(input, init);
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    const alert = await within(drawer).findByRole("alert", {}, WAIT);
    expect(alert).toHaveTextContent("Provider added");
    expect(alert).toHaveTextContent("Media delivery");
    expect(alert).toHaveTextContent("Write failed");
    expect(choice).toHaveTextContent("Redirect to the source");
    expect(guarded()).toBe(true);
    expect(fake.state.config.debrid!.providers![2]).toMatchObject({ kind: "alldebrid" });
    vi.mocked(fetch).mockImplementation(fake.fetch);
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(drawer).not.toBeInTheDocument(), WAIT);
    expect(calls(fake, "PUT", "/config/debrid")).toHaveLength(1);
    expect(fake.state.config.debrid!.providers).toHaveLength(3);
    expect(fake.state.config.server.mediaDeliveryProviders).toEqual({ alldebrid: "redirect" });
  });

  it("shows which edit succeeded even with field validation errors", async () => {
    const { fake } = renderApp("/sources/debrid?provider=0");
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    await choose(drawer, "Auto");
    fireEvent.change(within(drawer).getByLabelText("Name"), { target: { value: "Changed" } });
    vi.mocked(fetch).mockImplementation((input, init) => {
      if (String(input).endsWith("/config/server") && init?.method === "PUT") {
        const fields = [
          { field: "server.mediaDeliveryProviders.realdebrid", message: "Invalid mode" },
        ];
        return Promise.resolve(
          Response.json({ error: { code: "validation", fields } }, { status: 400 }),
        );
      }
      return fake.fetch(input, init);
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    const alert = await within(drawer).findByRole("alert", {}, WAIT);
    expect(alert).toHaveTextContent("Provider saved");
    expect(alert).toHaveTextContent("Media delivery");
    expect(alert).toHaveTextContent("Invalid mode");
    expect(guarded()).toBe(true);
  });

  it("leaves delivery alone and shows the error if the account fails", async () => {
    const { fake } = renderApp("/sources/debrid?provider=0");
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    await choose(drawer, "Auto");
    fireEvent.change(within(drawer).getByLabelText("Name"), { target: { value: "Changed" } });
    vi.mocked(fetch).mockImplementation((input, init) => {
      if (String(input).endsWith("/config/debrid") && init?.method === "PUT")
        return Promise.resolve(Response.json({ error: "Account rejected" }, { status: 400 }));
      return fake.fetch(input, init);
    });
    fireEvent.click(within(drawer).getByRole("button", { name: "Save" }));
    expect(await within(drawer).findByRole("alert", {}, WAIT)).toHaveTextContent(
      "Account rejected",
    );
    expect(calls(fake, "PUT", "/config/server")).toHaveLength(0);
    expect(guarded()).toBe(true);
  });

  it("keeps Like the server for Debridge, which the server's setting covers", async () => {
    renderApp("/sources/debrid?provider=1", {}, (fake) => {
      fake.state.config.debrid!.providers![1]!.kind = "debridge";
    });
    const drawer = await screen.findByRole("dialog", { name: "TorBox backup" }, WAIT);
    const choice = await within(drawer).findByRole("button", { name: "Media delivery" }, WAIT);
    expect(choice).toHaveTextContent("Like the server");
  });

  it("offers no choice for TorBox", async () => {
    renderApp("/sources/debrid?provider=1");
    const drawer = await screen.findByRole("dialog", { name: "TorBox backup" }, WAIT);
    await within(drawer).findByRole("button", { name: "Service" }, WAIT);
    expect(within(drawer).queryByRole("button", { name: "Media delivery" })).toBeNull();
  });

  it("keeps delivery read-only in a file-managed account drawer", async () => {
    renderApp("/sources/debrid?provider=0", { bootstrap: { sourcesFile: { debrid: ["rd-1"] } } });
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    expect(
      await within(drawer).findByRole("button", { name: "Media delivery" }, WAIT),
    ).toBeDisabled();
    expect(within(drawer).queryByRole("button", { name: "Save" })).toBeNull();
  });

  it("is locked when the environment sets it", async () => {
    renderApp("/sources/debrid?provider=0", {
      bootstrap: {
        environmentLocks: {
          "server.mediaDeliveryProviders": "ETHER_MEDIA_DELIVERY_PROVIDERS",
        },
      },
    });
    const drawer = await screen.findByRole("dialog", { name: "Real-Debrid" }, WAIT);
    expect(
      await within(drawer).findByRole("button", { name: "Media delivery" }, WAIT),
    ).toBeDisabled();
    expect(
      within(drawer).getByText("Set by the ETHER_MEDIA_DELIVERY_PROVIDERS environment variable."),
    ).toBeVisible();
  });
});
