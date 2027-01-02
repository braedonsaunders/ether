import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { ChannelExceptions, TidyPreview } from "../pages/livetv/ChannelTidy";
import { ChannelsWorkspace } from "../pages/livetv/ChannelsWorkspace";
import { createFakeServer } from "../mock/server";
import { changedChannelFields, emptyChannel, tv } from "../pages/livetv/model";
import { tidy, editRule, type Page } from "../pages/livetv/tidy";

const a = { sourceId: "a", group: "Weekend" };
const b = { sourceId: "b", group: "Weekend" };
const sample = {
  ...emptyChannel(),
  kind: "iptv" as const,
  ...a,
  id: "one",
  number: "412",
  name: "US| Harbor FHD",
};
const page: Page = { changed: 1, total: 1, rows: [{ ...sample, nextName: "Harbor" }] };
afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

function workspace() {
  const reload = vi.fn();
  render(
    <ChannelsWorkspace
      channels={[sample, { ...sample, ...b, id: "two", number: "413" }]}
      sources={[]}
      coverage={null}
      ownerGroups={[
        { id: "one", name: "Home", groups: [], channels: ["one"] },
        { id: "two", name: "Away", groups: [], channels: ["two"] },
      ]}
      scope={{ kind: "every" }}
      onScopeChange={vi.fn()}
      query="unrelated"
      filter="all"
      onFilterChange={vi.fn()}
      sort="number"
      onSortChange={vi.fn()}
      missingCount={0}
      selectedChannelId={null}
      busy={false}
      onOpenChannel={vi.fn()}
      onTidySaved={reload}
      onSaveOwnerGroups={vi.fn()}
      onUpdateOwnerGroups={vi.fn()}
      onSetChannelsApp={vi.fn()}
      onUpdateChannels={vi.fn()}
      onRenumberChannels={vi.fn()}
    />,
  );
  return reload;
}

it("sends just the favourite when the editor still shows a previous name", () => {
  const channel = { ...sample, name: "Harbor", favorite: false };
  expect(changedChannelFields(channel, { ...channel, favorite: true })).toEqual({ favorite: true });
  expect(changedChannelFields(channel, { ...channel, name: "Pines" })).toEqual({
    name: "Pines",
  });
});

const rule = { revision: "v1", groups: [a], keep: {} };

it("heads the preview with the selected group even when browsing filtered channels", async () => {
  vi.spyOn(tidy, "rule").mockResolvedValue(rule);
  vi.spyOn(tidy, "preview").mockResolvedValue(page);
  workspace();
  await screen.findAllByText("Clean up on");
  fireEvent.click(screen.getByLabelText("b · Weekend"));
  fireEvent.click(screen.getByText("Clean up"));
  await screen.findByText("Harbor");
  const toolbar = within(screen.getByRole("toolbar", { name: "Channels" }));
  expect(toolbar.getByText("b › Weekend")).toBeVisible();
  expect(toolbar.getByText("1 channel")).toBeVisible();
  fireEvent.keyDown(window, { key: "Escape" });
  expect(toolbar.getByText("Every channel")).toBeVisible();
});

it("previews exact groups across providers despite the channel filter and cancels", async () => {
  vi.spyOn(tidy, "rule").mockResolvedValue(rule);
  const preview = vi.spyOn(tidy, "preview").mockResolvedValue(page);
  const apply = vi.spyOn(tidy, "apply");
  workspace();
  await screen.findAllByText("Clean up on");
  fireEvent.click(screen.getByLabelText("a · Weekend"));
  expect(screen.getByText("Restore")).toBeEnabled();
  fireEvent.click(screen.getByLabelText("b · Weekend"));
  fireEvent.click(screen.getByText("Clean up"));
  await screen.findByText("Harbor");
  expect(screen.getByText("2 selected")).toBeVisible();
  expect(preview.mock.calls[0]?.[0]).toEqual({ ...rule, groups: [a, b] });
  fireEvent.keyDown(window, { key: "Escape" });
  expect(screen.queryByText("Harbor")).toBeNull();
  expect(apply).not.toHaveBeenCalled();
});

it("sends the reviewed All groups list and reloads after applying", async () => {
  vi.spyOn(tidy, "rule").mockImplementation(async (_, all) =>
    all ? { ...rule, groups: [a, b] } : rule,
  );
  vi.spyOn(tidy, "preview").mockResolvedValue(page);
  const apply = vi.spyOn(tidy, "apply").mockResolvedValue(page);
  const reload = workspace();
  fireEvent.click(screen.getByText("All groups"));
  await waitFor(() => expect(screen.getByText("Clean up")).toBeEnabled());
  fireEvent.click(screen.getByText("Clean up"));
  await screen.findByText("Harbor");
  fireEvent.click(screen.getByText("Apply"));
  await waitFor(() => expect(reload).toHaveBeenCalledOnce());
  expect(apply).toHaveBeenCalledWith({ ...rule, groups: [a, b] });
});

it("restores selected owner groups including selections outside the search", async () => {
  const owners = [{ ownerGroupId: "one" }, { ownerGroupId: "two" }];
  vi.spyOn(tidy, "rule").mockResolvedValue({ ...rule, groups: [a, ...owners] });
  const preview = vi.spyOn(tidy, "preview").mockResolvedValue(page);
  workspace();
  await screen.findAllByText("Clean up on");
  fireEvent.click(screen.getByRole("button", { name: "New" }));
  fireEvent.click(await screen.findByText("Manage groups…"));
  const drawer = within(await screen.findByRole("dialog", { name: "Manage groups" }));
  fireEvent.click(drawer.getByText("Home"));
  fireEvent.change(drawer.getByRole("searchbox"), { target: { value: "Away" } });
  fireEvent.click(drawer.getByText("Away"));
  fireEvent.click(drawer.getByText("Restore"));
  await screen.findByText("Harbor");
  expect(
    within(screen.getByRole("region", { name: "Channel preview" })).queryByRole("checkbox"),
  ).toBeNull();
  expect(preview.mock.calls[0]?.[0]).toEqual(rule);
});

it("pages the draft, unchecks a station and lets the owner check it again", async () => {
  vi.spyOn(tidy, "rule").mockResolvedValue(rule);
  const preview = vi
    .spyOn(tidy, "preview")
    .mockResolvedValueOnce({ ...page, total: 101 })
    .mockResolvedValueOnce({ ...page, total: 101, rows: [{ ...sample, nextName: "Last" }] })
    .mockResolvedValueOnce({ changed: 100, total: 100, rows: null })
    .mockResolvedValueOnce({
      changed: 100,
      total: 100,
      rows: [{ ...sample, id: "two", nextName: "Other" }],
    })
    .mockResolvedValueOnce({ ...page, rows: [{ ...sample, nextName: "Kept" }] })
    .mockResolvedValueOnce({ ...page, rows: null, total: 0 });
  const apply = vi.spyOn(tidy, "apply").mockRejectedValue({ status: 409 });
  render(
    <TidyPreview request={{ groups: [a], restore: false }} onSaved={vi.fn()} onCancel={vi.fn()} />,
  );
  fireEvent.click(await screen.findByText("Next"));
  fireEvent.click(await screen.findByText("Last"));
  await screen.findByText("Other");
  expect(preview.mock.calls[2]?.[0].keep).toEqual({ one: true });
  fireEvent.click(screen.getByText("Original"));
  await screen.findByText("Kept");
  expect(screen.getByRole("checkbox")).not.toBeChecked();
  fireEvent.click(screen.getByText("Kept"));
  await screen.findByText("No changes");
  fireEvent.click(screen.getByText("Apply"));
  expect(apply).toHaveBeenCalledWith(rule);
  await screen.findByRole("alert");
  expect(screen.getByText("Refresh preview")).toBeVisible();
});

it("restores headings and protects unsaved edits", async () => {
  vi.spyOn(tidy, "rule").mockResolvedValue(rule);
  const preview = vi.spyOn(tidy, "preview").mockResolvedValue(page);
  const props = { channel: { ...sample, tidy: { heading: true } }, onSaved: vi.fn() };
  const view = render(<ChannelExceptions {...props} dirty />);
  expect(screen.getByText("Restore")).toBeDisabled();
  view.rerender(<ChannelExceptions {...props} />);
  fireEvent.click(screen.getByText("Restore"));
  await screen.findByText("Harbor");
  expect(preview.mock.calls[0]?.[0]).toEqual({ ...rule, keep: { one: true } });
});

it("keeps the global choice across overlapping groups until explicitly cleared", () => {
  const keep = editRule(rule, { channel: "one", restore: true });
  const overlap = editRule(keep, { groups: [a, b], restore: false });
  expect(editRule(overlap, { groups: [b], restore: true })).toEqual(keep);
  expect(editRule(keep, { channel: "one", restore: false })).toEqual(rule);
  expect(editRule(keep, { restore: true })).toEqual({ ...rule, groups: [] });
});

it("applies through the mock owner API and restores names and headings", async () => {
  window.history.replaceState(null, "", "/?tidyFixture=1");
  vi.stubGlobal("fetch", createFakeServer().fetch);
  const signal = new AbortController().signal;
  const clean = await tidy.rule(signal, true);
  const first = await tidy.preview(clean, 0, false, signal);
  expect(first.rows).toContainEqual(
    expect.objectContaining({ name: "US| Harbor Sports FHD VIP", nextName: "Harbor Sports" }),
  );
  await tidy.apply(clean);
  await expect(tidy.apply(clean)).rejects.toMatchObject({ status: 409 });
  expect((await tv.channel("tidy-2")).tidy?.heading).toBe(true);
  await tv.editChannel("tidy-0", { favorite: true });
  expect((await tv.channel("tidy-0")).name).toBe("Harbor Sports");
  await tidy.apply(editRule(await tidy.rule(signal), { restore: true }));
  expect((await tv.channel("tidy-0")).name).toBe("US| Harbor Sports FHD VIP");
  expect((await tv.channel("tidy-2")).tidy?.heading).toBeFalsy();
  expect((await tv.channel("tidy-0")).favorite).toBe(true);
});

it("does not offer restore for an ordinary channel", () => {
  render(<ChannelExceptions channel={{ ...sample, tidy: {} }} onSaved={vi.fn()} />);
  expect(screen.queryByRole("button")).toBeNull();
});

it("previews and turns off an event schedule without removing cleanup", async () => {
  vi.spyOn(tidy, "rule").mockResolvedValue({ ...rule, schedule: [b] });
  const preview = vi.spyOn(tidy, "preview").mockResolvedValue(page);
  const apply = vi.spyOn(tidy, "apply").mockResolvedValue(page);
  workspace();
  await screen.findAllByText("Event schedule on");
  fireEvent.click(screen.getByLabelText("b · Weekend"));
  fireEvent.click(screen.getByText("Turn off schedule"));
  await screen.findByText("Harbor");
  expect(preview.mock.calls[0]?.[0]).toEqual({ ...rule, schedule: [] });
  expect(apply).not.toHaveBeenCalled();
  fireEvent.click(screen.getByText("Apply"));
  await waitFor(() => expect(apply).toHaveBeenCalledWith({ ...rule, schedule: [] }));
});
