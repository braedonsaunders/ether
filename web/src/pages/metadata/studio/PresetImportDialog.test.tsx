import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import { PresetImportDialog } from "./PresetImportDialog";

const config = `libraries:
  Movies:
    overlay_files:
      - default: resolution
  TV Shows:
    overlay_files:
      - default: ratings`;

describe("PresetImportDialog", () => {
  it("accepts pasted YAML and shows the compatibility report", async () => {
    const onPreview = vi.fn();
    render(<PresetImportDialog kind="kometa" onClose={vi.fn()} onPreview={onPreview} />);
    fireEvent.change(screen.getByLabelText("Paste YAML"), { target: { value: config } });
    fireEvent.click(screen.getByRole("button", { name: "Check import" }));
    expect(await screen.findByText("resolution")).toBeTruthy();
    expect(screen.getByText("Partial")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Preview in studio" }));
    expect(onPreview).toHaveBeenCalledWith(expect.objectContaining({ name: "Movies" }));
  });
  it("reads uploaded YAML and lets the user choose a source library", async () => {
    const onPreview = vi.fn();
    render(<PresetImportDialog kind="kometa" onClose={vi.fn()} onPreview={onPreview} />);
    const file = new File([config], "config.yml", { type: "text/yaml" });
    fireEvent.change(screen.getByLabelText("YAML files"), { target: { files: [file] } });
    fireEvent.click(screen.getByRole("button", { name: "Check import" }));
    expect(await screen.findByLabelText("Source library")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Source library"), { target: { value: "1" } });
    await waitFor(() => expect(screen.getByText("TV Shows")).toBeTruthy());
    fireEvent.click(screen.getByRole("button", { name: "Preview in studio" }));
    expect(onPreview).toHaveBeenCalledWith(expect.objectContaining({ name: "TV Shows" }));
  });
  it("disables preview when every overlay is skipped", async () => {
    render(<PresetImportDialog kind="kometa" onClose={vi.fn()} onPreview={vi.fn()} />);
    fireEvent.change(screen.getByLabelText("Paste YAML"), {
      target: { value: "- default: unknown" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Check import" }));
    expect(await screen.findByText("No compatible overlays to preview.")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Preview in studio" })).toBeDisabled();
  });
});
