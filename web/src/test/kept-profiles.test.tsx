import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import type { KeptProfileUse } from "../lib/keptProfiles";
import type { EtherConfig } from "../lib/types";
import { calls, renderApp } from "./harness";
import { renderAppWith } from "./routes";

afterEach(cleanup);
type Quality = EtherConfig["quality"];
const use = (name: string, titles: number, more: Partial<KeptProfileUse> = {}): KeptProfileUse => ({
  name,
  titles,
  shows: 0,
  imports: 0,
  ...more,
});
const open = async (name: string) => {
  fireEvent.click(await screen.findByRole("button", { name: `Edit ${name}` }));
  return within(await screen.findByRole("dialog", { name }));
};

describe("a profile that kept titles have", () => {
  it("says with a new name what the old one leads to", async () => {
    const { fake } = renderApp("/releases/profiles");
    const drawer = await open("1080p");
    fireEvent.change(drawer.getByLabelText("Name"), { target: { value: "Full HD" } });
    fireEvent.click(drawer.getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/quality")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/quality")[0]!.body as Quality;
    expect(body.formerProfiles).toEqual([{ from: "1080p", to: "Full HD" }]);
  });

  it("asks what they get when it is removed, with their number, though no rule uses it", async () => {
    const { fake } = renderApp(
      "/releases/profiles",
      { keptProfiles: [use("Spare", 12, { shows: 2, imports: 1 })] },
      ({ state }) => {
        const { quality } = state.config;
        quality.profiles!.push({ ...quality.profiles![0]!, name: "Spare" });
        quality.formerProfiles = [{ from: "Older", to: "Spare", renamed: true }];
      },
    );
    const drawer = await open("Spare");
    await waitFor(() => expect(calls(fake, "GET", "/kept/profiles").length).toBeGreaterThan(0));
    fireEvent.click(drawer.getByRole("button", { name: "Remove profile" }));
    expect(await drawer.findByText(/^Used by: 15 kept titles and shows\./)).toBeVisible();
    expect(drawer.getByText(/better starts.*still without a copy may be searched/)).toBeVisible();
    fireEvent.click(drawer.getByRole("button", { name: "Remove and switch" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/quality")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/quality")[0]!.body as Quality;
    expect(body.profiles?.map((p) => p.name)).toEqual(["4K", "1080p"]);
    // The word for this one alone: the server keeps the others.
    expect(body.formerProfiles).toEqual([{ from: "Spare", to: "4K" }]);
  });

  it("asks after the server refused, when the page did not know", async () => {
    let puts = 0;
    renderAppWith(
      "/releases/profiles",
      (method, path) =>
        method === "PUT" && path === "/config/quality" && ++puts === 1
          ? Response.json(
              {
                error: {
                  code: "profile_in_use",
                  message: "in use",
                  profiles: [use("Spare", 3)],
                },
              },
              { status: 409 },
            )
          : undefined,
      {},
      ({ state }) => {
        const { quality } = state.config;
        quality.profiles!.push({ ...quality.profiles![0]!, name: "Spare" });
      },
    );
    const drawer = await open("Spare");
    fireEvent.click(drawer.getByRole("button", { name: "Remove profile" }));
    const confirm = await screen.findByRole("dialog", { name: "Remove profile?" });
    fireEvent.click(within(confirm).getByRole("button", { name: "Remove" }));
    expect(await drawer.findByText(/^Used by: 3 kept titles and shows\./)).toBeVisible();
    fireEvent.click(drawer.getByRole("button", { name: "Remove and switch" }));
    await waitFor(() => expect(puts).toBe(2));
  });

  it("says when it is gone, and gives its titles the one that is chosen", async () => {
    const { fake } = renderApp("/releases/profiles", {
      keptProfiles: [use("4K", 5), use("Old HD", 1, { gone: true })],
    });
    expect(await screen.findByText("The profile Old HD is not there any more")).toBeVisible();
    expect(screen.queryByText("The profile 4K is not there any more")).toBeNull();
    expect(screen.getByText(/^Used by: 1 kept title or show\./)).toBeVisible();
    expect(screen.getByRole("button", { name: "Use this profile" })).toBeDisabled();
    fireEvent.click(screen.getByRole("button", { name: "Use instead of Old HD" }));
    fireEvent.click(await screen.findByRole("option", { name: "1080p" }));
    fireEvent.click(screen.getByRole("button", { name: "Use this profile" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/quality")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/quality")[0]!.body as Quality;
    expect(body.formerProfiles).toEqual([{ from: "Old HD", to: "1080p" }]);
    expect(body.default).toBe("1080p");
  });

  it("never sends back the entries that it read", async () => {
    const { fake } = renderApp("/releases/profiles", {}, ({ state }) => {
      state.config.quality.formerProfiles = [{ from: "Older", to: "1080p" }];
    });
    const drawer = await open("1080p");
    fireEvent.click(drawer.getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/quality")).toHaveLength(1));
    expect(calls(fake, "PUT", "/config/quality")[0]!.body).not.toHaveProperty("formerProfiles");
  });

  it("sends no word for an emptied name, which the server refuses at its field", async () => {
    const { fake } = renderApp("/releases/profiles");
    const drawer = await open("1080p");
    fireEvent.change(drawer.getByLabelText("Name"), { target: { value: "" } });
    fireEvent.click(drawer.getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/quality")).toHaveLength(1));
    expect(calls(fake, "PUT", "/config/quality")[0]!.body).not.toHaveProperty("formerProfiles");
  });

  it("asks for nothing without permission to see Sources", async () => {
    const { fake } = renderApp("/releases/profiles", {
      keptProfiles: [use("Old HD", 1, { gone: true })],
      bootstrap: {
        authenticated: true,
        authRequired: true,
        admins: {
          id: 5,
          name: "Sam",
          role: { id: 1, name: "r", permissions: ["server.view", "server.manage"], members: 1 },
        },
      },
    });
    await waitFor(() => expect(calls(fake, "GET", "/config").length).toBeGreaterThan(0));
    expect(calls(fake, "GET", "/kept/profiles")).toHaveLength(0);
    expect(screen.queryByText(/is not there any more/)).toBeNull();
  });
});
