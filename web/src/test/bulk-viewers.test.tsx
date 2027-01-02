import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

async function selectSamAndKids() {
  fireEvent.click(await screen.findByRole("checkbox", { name: "Select Sam Rivera" }, WAIT));
  fireEvent.click(screen.getByRole("checkbox", { name: "Select The Kids" }));
  return screen.findByRole("region", { name: "Selected viewers" }, WAIT);
}

describe("Bulk viewer actions", () => {
  it("leaves the owner out of the selection", async () => {
    renderApp("/viewers");
    await screen.findByRole("checkbox", { name: "Select Sam Rivera" }, WAIT);
    expect(screen.queryByRole("checkbox", { name: "Select Alex Rivera" })).toBeNull();
    expect(screen.queryByRole("region", { name: "Selected viewers" })).toBeNull();
  });

  it("puts the actions into the page header and leaves the list where it is", async () => {
    renderApp("/viewers");
    const table = await screen.findByRole("table", {}, WAIT);
    const before = table.parentElement?.previousElementSibling ?? null;
    expect(screen.getByRole("button", { name: "Add viewer" })).toBeInTheDocument();
    const bar = await selectSamAndKids();
    expect(bar.closest(".domain-page-scroll")).toBeNull();
    expect(table.parentElement?.previousElementSibling ?? null).toBe(before);
    expect(screen.queryByRole("button", { name: "Add viewer" })).toBeNull();
    fireEvent.click(within(bar).getByRole("button", { name: "Clear selection" }));
    expect(await screen.findByRole("button", { name: "Add viewer" }, WAIT)).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Selected viewers" })).toBeNull();
  });

  it("copies one viewer's settings onto every selected viewer", async () => {
    const { fake } = renderApp("/viewers");
    const bar = await selectSamAndKids();
    expect(within(bar).getByText("2 viewers selected")).toBeInTheDocument();
    fireEvent.click(within(bar).getByRole("button", { name: /Copy settings from/ }));
    const dialog = await screen.findByRole(
      "dialog",
      { name: "Copy settings from another viewer" },
      WAIT,
    );
    // The selected viewers can't be the template.
    expect(within(dialog).queryByRole("radio", { name: /Sam Rivera/ })).toBeNull();
    fireEvent.click(await within(dialog).findByRole("radio", { name: /Jordan Lee/ }, WAIT));
    fireEvent.click(within(dialog).getByRole("button", { name: "Copy settings" }));
    const confirm = await screen.findByRole(
      "dialog",
      { name: /Copy Jordan Lee's settings to 2 viewers\?/ },
      WAIT,
    );
    fireEvent.click(within(confirm).getByRole("button", { name: "Copy settings" }));
    await waitFor(() => expect(calls(fake, "PUT", "/stream-preferences/3")).toHaveLength(1), WAIT);
    for (const id of [2, 3]) {
      expect(calls(fake, "PATCH", `/users/${id}`)).toHaveLength(1);
      expect(calls(fake, "PUT", `/safety/policies/${id}`)).toHaveLength(1);
      expect(calls(fake, "PUT", `/stream-preferences/${id}`)).toHaveLength(1);
    }
    expect(calls(fake, "PATCH", "/users/4")).toHaveLength(0);
  });

  it("pauses and signs out every selected viewer after confirming", async () => {
    const { fake } = renderApp("/viewers");
    const bar = await selectSamAndKids();
    fireEvent.click(within(bar).getByRole("button", { name: "Pause access" }));
    fireEvent.click(
      within(
        await screen.findByRole("dialog", { name: "Pause access for 2 viewers?" }, WAIT),
      ).getByRole("button", { name: "Pause access" }),
    );
    await waitFor(() => expect(calls(fake, "POST", "/users/3/pause")).toHaveLength(1), WAIT);
    expect(calls(fake, "POST", "/users/2/pause")).toHaveLength(1);

    const after = await screen.findByRole("region", { name: "Selected viewers" }, WAIT);
    fireEvent.click(within(after).getByRole("button", { name: "Sign out everywhere" }));
    fireEvent.click(
      within(
        await screen.findByRole("dialog", { name: "Sign 2 viewers out everywhere?" }, WAIT),
      ).getByRole("button", { name: "Sign out everywhere" }),
    );
    await waitFor(() => expect(calls(fake, "POST", "/users/3/signout")).toHaveLength(1), WAIT);
    expect(calls(fake, "POST", "/users/2/signout")).toHaveLength(1);
  });
});
