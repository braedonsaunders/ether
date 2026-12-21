import { cleanup, fireEvent, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { renderAppWith } from "./routes";

const WAIT = { timeout: 4000 };

// The kept list answers empty here; these cases are about where Pinned lives.
const emptyKept = (method: string, path: string) => {
  if (method === "GET" && path === "/kept") return { keeps: [], batches: {}, attention: false };
};

describe("Kept tab with pins inside", () => {
  it("names the tab Kept and shows kept titles first", async () => {
    const { fake } = renderAppWith("/releases/kept", emptyKept);
    expect(await screen.findByRole("heading", { name: "Kept titles" }, WAIT)).toBeInTheDocument();
    expect(await screen.findByText("Nothing is kept yet.", {}, WAIT)).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Kept", selected: true })).toBeInTheDocument();
    expect(screen.queryByRole("tab", { name: "Pinned" })).toBeNull();
    // The pin settings are read only when their sub-tab is open.
    expect(fake.state.calls.some((c) => c.path === "/config")).toBe(false);
  });

  it("lands the old Pinned address on the pins inside Kept", async () => {
    const { fake } = renderAppWith("/releases/pinned", emptyKept);
    expect(
      await screen.findByRole("tab", { name: "Pinned releases", selected: true }, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Kept", selected: true })).toBeInTheDocument();
    expect(await screen.findByRole("columnheader", { name: "Mode" }, WAIT)).toBeInTheDocument();
    expect(fake.state.calls.some((c) => c.path.startsWith("/kept"))).toBe(false);
  });

  it("keeps the query of the old Pinned address and lists kept titles for any other section", async () => {
    renderAppWith("/releases/pinned?origin=ix", emptyKept);
    expect(
      await screen.findByRole("tab", { name: "Pinned releases", selected: true }, WAIT),
    ).toBeInTheDocument();
    cleanup();
    renderAppWith("/releases/kept?section=other", emptyKept);
    expect(await screen.findByText("Nothing is kept yet.", {}, WAIT)).toBeInTheDocument();
  });

  it("keeps the old Pinned settings address", async () => {
    renderAppWith("/releases/pinned?section=settings", emptyKept);
    expect(
      await screen.findByRole("tab", { name: "Settings", selected: true }, WAIT),
    ).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Kept", selected: true })).toBeInTheDocument();
  });

  it("keeps an unsaved pin setting when switching sub-tabs", async () => {
    renderAppWith("/releases/kept?section=settings", emptyKept);
    const toggle = await screen.findByRole("switch", { name: "Check preferred pins" }, WAIT);
    expect(toggle).not.toBeChecked();
    fireEvent.click(toggle);
    fireEvent.click(screen.getByRole("tab", { name: "Pinned releases" }));
    expect(
      await screen.findByRole("tab", { name: "Pinned releases", selected: true }, WAIT),
    ).toBeInTheDocument();
    fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
    const again = await screen.findByRole("switch", { name: "Check preferred pins" }, WAIT);
    expect(again).toBeChecked();
    expect(screen.getByRole("region", { name: "Unsaved changes" })).toBeInTheDocument();
  });

  it("tells an administrator who may not read the settings that only the owner can change them", async () => {
    renderAppWith("/releases/kept?section=settings", (method, path, _body, query) => {
      if (method === "GET" && path === "/config" && !query.has("include"))
        return new Response(JSON.stringify({ error: { code: "forbidden", message: "x" } }), {
          status: 403,
          headers: { "Content-Type": "application/json" },
        });
      return emptyKept(method, path);
    });
    expect(
      await screen.findByText("Only the owner can change these settings.", {}, WAIT),
    ).toBeInTheDocument();
  });
});
