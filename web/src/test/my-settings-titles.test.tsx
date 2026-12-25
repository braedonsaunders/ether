import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { MySettings } from "../pages/me/MySettings";

it("lets a kid hide one movie by name", async () => {
  const bodies: unknown[] = [];
  let hides: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      if (url.includes("/titles")) {
        expect(url).toBe("/ether/api/me/settings/titles?q=shr");
        return new Response(
          JSON.stringify({ titles: [{ key: "808", title: "Shrek", year: 2001, type: "movie" }] }),
        );
      }
      if (init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as { catalogueHides: unknown[] };
        bodies.push(body);
        hides = body.catalogueHides;
      }
      return new Response(
        JSON.stringify({
          kid: true,
          keys: ["libraries", "catalogue"],
          locks: { libraries: false, catalogue: false },
          settings: { hiddenLibraries: [], libraryOrder: [], catalogueHides: hides },
          libraries: [{ id: 1, name: "Movies", hidden: false }],
          rowKinds: [],
        }),
      );
    }),
  );
  render(<MySettings token="grant" />);
  expect(await screen.findByText("Movies")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Add rule" }));
  fireEvent.change(screen.getByLabelText("Search titles"), { target: { value: "shr" } });
  fireEvent.click(await screen.findByText("Shrek (2001)"));
  fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
  await waitFor(() =>
    expect(bodies).toEqual([
      {
        catalogueHides: [
          {
            action: "hide",
            mediaType: "mixed",
            match: "all",
            rules: [{ field: "title", op: "in", value: ["808"], labels: ["Shrek (2001)"] }],
          },
        ],
      },
    ]),
  );
  // The saved rule shows the movie's name, and can be taken off again.
  expect(await screen.findByRole("button", { name: "Remove Shrek (2001)" })).toBeInTheDocument();
});
