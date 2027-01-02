import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { ChannelFailing } from "../pages/livetv/ChannelFailing";

describe("a channel that doesn't work", () => {
  it("is named in words beside its sign", () => {
    const sign = (words: string) => screen.getByText(words).parentElement?.querySelector("svg");
    const { container, rerender } = render(<ChannelFailing value="recently" />);
    expect(sign("Failed recently")).not.toBeNull();
    rerender(<ChannelFailing value="for_a_day" />);
    expect(sign("Down over a day")).not.toBeNull();
    rerender(<ChannelFailing value="for_a_day" short />);
    expect(sign("Still down")).not.toBeNull();
    rerender(<ChannelFailing />);
    expect(container.textContent).toBe("");
  });
});
