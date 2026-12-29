import { cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";
import type { ProfileUpgrade, QualityProfile } from "../lib/types";
import { calls, renderApp } from "./harness";
import { renderAppWith } from "./routes";

afterEach(cleanup);

/** The drawer of the profile 1080p, which has these settings. */
async function edit(upgrade?: ProfileUpgrade, imported?: QualityProfile["import"]) {
  const { fake } = renderApp("/releases/profiles", {}, ({ state }) => {
    if (imported) state.config.quality.profiles![1]!.import = imported;
    if (upgrade) state.config.quality.profiles![1]!.upgrade = upgrade;
  });
  fireEvent.click(await screen.findByRole("button", { name: "Edit 1080p" }));
  const drawer = within(await screen.findByRole("dialog", { name: "1080p" }));
  await drawer.findByText("Better copies for kept titles");
  /** Saves, and gives the profile as it was sent. */
  const save = async () => {
    fireEvent.click(drawer.getByRole("button", { name: "Save profile" }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/quality")).toHaveLength(1));
    const body = calls(fake, "PUT", "/config/quality")[0]!.body as { profiles: QualityProfile[] };
    return body.profiles[1]!;
  };
  const choose = async (field: string, option: string | RegExp) => {
    fireEvent.click(drawer.getByRole("button", { name: field }));
    fireEvent.click(await screen.findByRole("option", { name: option }));
  };
  return { drawer, save, choose };
}

describe("better copies in a profile", () => {
  it.each<[string, ProfileUpgrade | undefined]>([
    ["nothing", undefined],
    ["no part", {}],
    ["off", { allowed: false }],
    ["on in so many words", { allowed: true }],
    ["zeros", { untilScore: 0, minScoreGain: 0 }],
    ["a target nobody knows", { untilQuality: "unknown:Raw-HD", untilScore: -5 }],
    ["all of it", { allowed: true, untilQuality: "webdl-1080", untilScore: 10, minScoreGain: 1 }],
  ])("sends %s as it was when something else changes", async (_name, upgrade) => {
    const { drawer, save } = await edit(upgrade);
    // Looking at a field changes nothing either.
    for (const field of drawer.queryAllByRole("spinbutton")) {
      fireEvent.focus(field);
      fireEvent.blur(field);
    }
    fireEvent.change(drawer.getByLabelText("Name"), { target: { value: "Full HD" } });
    const sent = await save();
    expect(sent.name).toBe("Full HD");
    expect("upgrade" in sent).toBe(upgrade !== undefined);
    expect(sent.upgrade).toStrictEqual(upgrade);
  });

  it("sends what was chosen and nothing beside it", async () => {
    const { drawer, save, choose } = await edit();
    await choose("Stop at quality", "720p");
    fireEvent.change(drawer.getByLabelText("Go on until score"), { target: { value: "0" } });
    fireEvent.change(drawer.getByLabelText("Smallest gain"), { target: { value: "25" } });
    expect((await save()).upgrade).toStrictEqual({
      untilQuality: "remux-720",
      untilScore: 0,
      minScoreGain: 25,
    });
  });

  it("takes a score below zero", async () => {
    const { drawer, save } = await edit({ untilScore: 10 });
    fireEvent.change(drawer.getByLabelText("Go on until score"), { target: { value: "-5" } });
    expect((await save()).upgrade).toStrictEqual({ untilScore: -5 });
  });

  it("takes a setting out when its default is chosen", async () => {
    const { drawer, save, choose } = await edit({
      untilQuality: "webdl-720",
      untilScore: 10,
      minScoreGain: 5,
    });
    await choose("Stop at quality", "Best in the list (1080p)");
    fireEvent.change(drawer.getByLabelText("Go on until score"), { target: { value: "" } });
    fireEvent.change(drawer.getByLabelText("Smallest gain"), { target: { value: "1" } });
    expect("upgrade" in (await save())).toBe(false);
  });

  it("switches upgrades off and keeps the other settings", async () => {
    const { drawer, save } = await edit({ untilScore: 10 });
    fireEvent.click(drawer.getByRole("switch", { name: "Replace kept copies with better ones" }));
    expect(drawer.queryByLabelText("Go on until score")).toBeNull();
    expect((await save()).upgrade).toStrictEqual({ allowed: false, untilScore: 10 });
  });

  it("asks for another target once its quality is out of the list, and drops none", async () => {
    const { drawer, save, choose } = await edit({ untilQuality: "webdl-720" });
    const warning = /^This quality is not in the list above/;
    expect(drawer.queryByText(warning)).toBeNull();
    fireEvent.click(drawer.getByRole("button", { name: "Split 720p into one row per quality" }));
    expect(drawer.queryByText(warning)).toBeNull();
    fireEvent.click(drawer.getByRole("button", { name: "Remove WEB-DL 720p" }));
    expect(drawer.getByText(warning)).toBeVisible();
    expect(drawer.getByRole("button", { name: "Stop at quality" })).toHaveTextContent(
      "WEB-DL 720p",
    );
    await choose("Stop at quality", "HDTV 720p");
    expect(drawer.queryByText(warning)).toBeNull();
    expect((await save()).upgrade).toStrictEqual({ untilQuality: "hdtv-720" });
  });

  it("stays at a row when the quality that stood for it is taken out", async () => {
    const { drawer, save, choose } = await edit();
    await choose("Stop at quality", "720p");
    fireEvent.click(drawer.getByRole("button", { name: "Remove Remux 720p" }));
    expect(drawer.queryByText(/^This quality is not in the list above/)).toBeNull();
    expect(drawer.getByRole("button", { name: "Stop at quality" })).toHaveTextContent("720p");
    expect((await save()).upgrade).toStrictEqual({ untilQuality: "bluray-720" });
  });

  it.each<[string, QualityProfile["import"], boolean]>([
    ["that is synced", { source: "trash", app: "radarr" } as QualityProfile["import"], true],
    [
      "that is not",
      { source: "trash", app: "radarr", noSync: true } as QualityProfile["import"],
      false,
    ],
    ["of one's own", undefined, false],
  ])("says for a profile %s whether a sync sets them again", async (_name, imported, says) => {
    const { drawer } = await edit(undefined, imported);
    expect(!!drawer.queryByText("A sync sets these again, except that off stays off.")).toBe(says);
  });

  it("shows an imported target that the profile does not list, with a warning", async () => {
    const { drawer } = await edit({ untilQuality: "unknown:Raw-HD" });
    expect(drawer.getByRole("button", { name: "Stop at quality" })).toHaveTextContent(/^Raw-HD$/);
    expect(drawer.getByText(/^This quality is not in the list above/)).toBeVisible();
  });

  it("shows a refused setting where it is, from any tab", async () => {
    renderAppWith("/releases/profiles", (method, path) =>
      method === "PUT" && path === "/config/quality"
        ? Response.json(
            {
              error: {
                code: "validation_failed",
                message: "Check the fields.",
                fields: [
                  { field: "quality.profiles[1].upgrade.untilScore", message: "score too high" },
                ],
              },
            },
            { status: 422 },
          )
        : undefined,
    );
    fireEvent.click(await screen.findByRole("button", { name: "Edit 1080p" }));
    const drawer = within(await screen.findByRole("dialog", { name: "1080p" }));
    fireEvent.click(drawer.getByRole("tab", { name: "Limits" }));
    fireEvent.click(drawer.getByRole("button", { name: "Save profile" }));
    const section = await drawer.findByLabelText("Go on until score");
    expect(section).toBeInvalid();
    expect(drawer.getByText("score too high")).toHaveAttribute("role", "alert");
    expect(section.closest("[data-setting]")).toHaveTextContent("score too high");
  });
});
