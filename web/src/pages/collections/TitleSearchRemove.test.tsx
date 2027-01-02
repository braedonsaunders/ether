import { useState } from "react";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TitleListPicker } from "../../components/pickers";
import { api } from "../../lib/api";
import type { Source, TitleCard } from "../../lib/contract";
import type { SourceDescriptor } from "../../lib/rules";
import { SourceEditor } from "./SourceEditor";
import { WatchOrderEditor } from "./WatchOrderEditor";

const heat: TitleCard = { key: "1", itemRef: "movie:1", type: "movie", title: "Heat" };
const ronin: TitleCard = { key: "2", itemRef: "movie:2", type: "movie", title: "Ronin" };

const titlesSource: SourceDescriptor = {
  kind: "collectionSource",
  id: "titles",
  owner: "core",
  label: { resolved: "Picked titles" },
  meta: { editor: "titles" },
};

function mockApi() {
  vi.spyOn(api, "searchCatalog").mockResolvedValue([heat, ronin]);
}

async function search(label = "Search titles") {
  fireEvent.change(screen.getByRole("textbox", { name: label }), { target: { value: "he" } });
  return within(await screen.findByRole("list", { name: "Search results" }));
}

afterEach(() => vi.restoreAllMocks());

describe("removing a title from the collection search", () => {
  // A title picked before item refs were saved is listed by its plain key.
  it.each(["movie:1", "1"])(
    "removes a hand-picked title saved as %s, and adds it back",
    async (id) => {
      mockApi();
      function Harness() {
        const [source, setSource] = useState<Source>({
          kind: "titles",
          keys: [id, "movie:9"],
        } as unknown as Source);
        return (
          <>
            <SourceEditor
              source={source}
              index={0}
              region="US"
              removable={false}
              onChange={setSource}
              onRemove={() => {}}
              descriptor={titlesSource}
              descriptors={[titlesSource]}
            />
            <output>{JSON.stringify(source)}</output>
          </>
        );
      }
      render(<Harness />);
      const keys = () => JSON.parse(screen.getByText(/"kind":"titles"/).textContent!).keys;
      const results = await search();
      expect(results.queryByRole("button", { name: "Remove Ronin" })).toBeNull();
      // The row itself does nothing once added; only the X removes.
      expect(results.getByRole("button", { name: /Heat.*Added/ })).toBeDisabled();

      fireEvent.click(results.getByRole("button", { name: "Remove Heat" }));
      expect(keys()).toEqual(["movie:9"]);
      expect(results.queryByText("Added")).toBeNull();

      fireEvent.click(results.getByRole("button", { name: /Heat.*Add/ }));
      expect(keys()).toEqual(["movie:9", "movie:1"]);
    },
  );

  it("removes a film from a watch order", async () => {
    mockApi();
    const onChange = vi.fn();
    render(<WatchOrderEditor keys={["1", "9"]} onChange={onChange} />);
    fireEvent.click(screen.getByRole("button", { name: "Add" }));
    const results = await search();
    fireEvent.click(results.getByRole("button", { name: "Remove Heat" }));
    expect(onChange).toHaveBeenCalledWith(["9"]);
  });

  it("removes a title from a title rule", async () => {
    mockApi();
    const onChange = vi.fn();
    render(
      <TitleListPicker
        value={[
          { key: "movie:1", title: "Heat" },
          { key: "movie:9", title: "Alien" },
        ]}
        onChange={onChange}
        ariaLabel="Titles"
        useItemRef
      />,
    );
    const results = await search("Titles");
    fireEvent.click(results.getByRole("button", { name: "Remove Heat" }));
    expect(onChange).toHaveBeenCalledWith([{ key: "movie:9", title: "Alien" }]);
  });
});
