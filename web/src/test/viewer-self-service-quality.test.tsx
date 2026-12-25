import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { ViewerSelfService } from "../pages/viewers/ViewerSelfService";

it("lets the owner change what a viewer chose, locked or not", async () => {
  let settings = { preferredQuality: "auto", hiddenRows: ["trending"], bedtime: null };
  const bodies: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as Partial<typeof settings>;
        bodies.push(body);
        settings = { ...settings, ...body };
      }
      const keys = ["home", "quality", "bedtime"];
      const locks = { home: true, quality: true, bedtime: false };
      return new Response(
        JSON.stringify({
          owner: false,
          kid: false,
          keys,
          viewerKeys: keys,
          locks,
          adultLibraries: [],
          own: { kid: false, keys, locks, settings, rowKinds: ["trending"] },
        }),
      );
    }),
  );
  render(<ViewerSelfService id={7} />);
  expect(await screen.findByText("What this viewer chose")).toBeInTheDocument();
  fireEvent.click(screen.getByLabelText("Trending"));
  // The select's own element: its label is on the menu button beside it.
  const quality = () => document.querySelector("select") as HTMLSelectElement;
  fireEvent.change(quality(), { target: { value: "720p" } });
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() => expect(bodies).toEqual([{ hiddenRows: [], preferredQuality: "720p" }]));
  await waitFor(() => expect(quality()).toHaveValue("720p"));
  expect(screen.getByLabelText("Lock Quality")).toBeChecked();
  // Bedtime has its own console control, so only its lock is here.
  expect(screen.getAllByText("Bedtime")).toHaveLength(1);
});
