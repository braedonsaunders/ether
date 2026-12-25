import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { MySettings } from "../pages/me/MySettings";

const reply = (versionChoices: unknown[]) => ({
  kid: false,
  keys: ["quality"],
  locks: { quality: false },
  settings: { preferredQuality: "auto" },
  rowKinds: [],
  versionChoices,
});

it("puts a picked version back to automatic and keeps unsaved edits", async () => {
  const bodies: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (_url: string, init?: RequestInit) => {
      if (init?.method !== "PUT") {
        return new Response(
          JSON.stringify(
            reply([{ id: "7", title: "Family Guy", kind: "show", label: "1080p WEB-DL" }]),
          ),
        );
      }
      bodies.push(JSON.parse(String(init.body)));
      return new Response(JSON.stringify(reply([])));
    }),
  );
  render(<MySettings token="grant" />);
  expect(await screen.findByText("Whole show · 1080p WEB-DL")).toBeInTheDocument();
  const quality = () => document.querySelector("select") as HTMLSelectElement;
  fireEvent.change(quality(), { target: { value: "720p" } });
  fireEvent.click(screen.getByRole("button", { name: "Use automatic for Family Guy" }));
  await waitFor(() => expect(screen.queryByText("Family Guy")).not.toBeInTheDocument());
  expect(bodies).toEqual([{ useAutomatic: ["7"] }]);
  expect(screen.queryByText("Your choices")).not.toBeInTheDocument();
  expect(quality()).toHaveValue("720p");
});
