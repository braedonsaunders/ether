import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import type { ObjectPlacement, Overlays } from "../pages/metadata/model";
import { renderAppWith } from "./routes";

async function openBackdrop(placement?: ObjectPlacement) {
  let saved: Overlays | undefined;
  renderAppWith("/metadata/artwork", (method, path, body, query) => {
    if (path === "/collections/preview")
      return {
        items: [{ key: "1000000000000001", type: "movie", title: "Orbit", poster: "/poster.jpg" }],
        total: 1,
      };
    if (path === "/discovery/overlays/settings") {
      if (method === "PUT") {
        saved = body as Overlays;
        return body;
      }
      return {
        enabled: true,
        artworkMode: "textless",
        details: true,
        ratings: true,
        ratingLayout: "minimalist",
        canvas: {
          landscapeLook: {
            artwork: "textless",
            logoScale: 1.3,
            details: ["genre", "year", "score"],
          },
          objects: placement ? { logo: placement } : undefined,
        },
      };
    }
    if (path.startsWith("/discovery/overlays/canvas/")) {
      // Server measurements for a one-line logo at 1920 x 1080. After
      // resizing the server returns a raised Y and the same natural raster.
      const config = JSON.parse(query.get("settings") ?? "{}");
      const scale = config.canvas?.objects?.logo?.scale ?? 1;
      return {
        width: 1920,
        height: 1080,
        base: "/background.jpg",
        layers: [
          {
            id: "logo",
            kind: "logo",
            src: "/logo.png",
            naturalX: 82 / 1920,
            naturalY: 803 / 1080,
            naturalWidth: 1095 / 1920,
            naturalHeight: 226 / 1080,
            x: 82 / 1920,
            y: scale === 1 ? 803 / 1080 : 0.62166,
            width: (1095 * scale) / 1920,
            height: (226 * scale) / 1080,
          },
        ],
      };
    }
  });
  const formats = await screen.findByRole("group", { name: "Artwork format" }, { timeout: 5000 });
  fireEvent.click(within(formats).getByRole("button", { name: "Backdrop" }));
  const stage = await screen.findByRole(
    "application",
    { name: "Poster editor canvas" },
    { timeout: 5000 },
  );
  stage.getBoundingClientRect = () => new DOMRect(0, 0, 1920, 1080);
  stage.setPointerCapture = vi.fn();
  fireEvent.pointerDown(stage, { button: 0, clientX: 250, clientY: 890 });
  fireEvent.pointerUp(stage);
  return {
    stage,
    resize() {
      const handle = stage.querySelector('[data-mode="resize:e"]')!;
      fireEvent.pointerDown(handle, { button: 0, clientX: 1177, clientY: 916 });
      fireEvent.pointerMove(stage, { clientX: 1377, clientY: 916 });
      fireEvent.pointerUp(stage);
    },
    async save() {
      fireEvent.click(screen.getByRole("button", { name: "Save" }));
      await waitFor(() => expect(saved).toBeDefined());
      return saved?.canvas?.objects?.logo;
    },
  };
}

it("saves only scale after resizing a one-line logo and uses the server's automatic Y", async () => {
  const { stage, resize, save } = await openBackdrop();
  resize();
  await waitFor(() =>
    expect(stage.querySelector<HTMLImageElement>('img[src="/logo.png"]')?.style.top).toBe(
      "62.166%",
    ),
  );
  expect(await save()).toEqual({ scale: 1.1826 });
});

it("keeps hand-placed coordinates when resizing", async () => {
  const { resize, save } = await openBackdrop({ x: 0.1, y: 0.72 });
  resize();
  expect(await save()).toEqual({ scale: 1.1826, x: 0.1, y: 0.72 });
});

it.each([
  {
    gesture: "horizontal drag with 5 px of drift",
    dx: 200,
    dy: 5,
    altKey: false,
    expected: { x: 0.1469 },
  },
  {
    gesture: "10% upward drag with 5 px of drift",
    dx: 5,
    dy: -108,
    altKey: false,
    expected: { y: 0.6435 },
  },
  {
    gesture: "Alt drag with 5 px of drift",
    dx: 200,
    dy: 5,
    altKey: true,
    expected: { x: 0.1469, y: 0.7481 },
  },
])("saves the intended axes on a $gesture", async ({ dx, dy, altKey, expected }) => {
  const { stage, save } = await openBackdrop();
  fireEvent.pointerDown(stage, { button: 0, clientX: 250, clientY: 890 });
  fireEvent.pointerMove(stage, { clientX: 250 + dx, clientY: 890 + dy, altKey });
  fireEvent.pointerUp(stage);
  expect(await save()).toEqual(expected);
});

it("leaves X automatic on a vertical keyboard nudge", async () => {
  const { save } = await openBackdrop();
  fireEvent.keyDown(window, { key: "ArrowUp" });
  expect(await save()).toEqual({ y: 0.7385 });
});
