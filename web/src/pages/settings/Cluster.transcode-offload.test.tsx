import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { ClusterConsole, ClusterControl, ClusterStatus } from "../../lib/types";
import { renderApp } from "../../test/harness";

const WAIT = { timeout: 4000 };

async function openNodeDrawer(name: string) {
  const row = await screen.findByRole("row", { name: new RegExp(name) }, WAIT);
  fireEvent.click(within(row).getByRole("link", { name }));
  return screen.findByRole("dialog", { name: new RegExp(name) }, WAIT);
}

describe("Cluster › Transcode offload controls and remote encodes", () => {
  it.each([
    { working: true, accepting: false },
    { working: true, accepting: true },
    { working: false, accepting: true },
    { working: false, accepting: false },
  ])("omits the sharing switch on a full server with %o", async ({ working, accepting }) => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/nodes/n-den/control")) {
          const control = (await response.json()) as ClusterControl;
          control.observed.hardwareEncoderWorking = working;
          control.observed.acceptRemoteTranscodes = accepting;
          return Response.json(control);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("den");
    const pause = await within(drawer).findByRole("switch", { name: "Pause new streams" }, WAIT);
    await waitFor(() => expect(pause).toBeEnabled(), WAIT);
    expect(
      within(drawer).queryByRole("switch", { name: "Accept transcodes from other nodes" }),
    ).toBeNull();
  });

  it("does not offer the switch on a specialist transcode-only node", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/")) {
          const status = (await response.json()) as ClusterStatus;
          for (const n of status.nodes ?? []) {
            if (n.id === "n-attic") {
              n.caps.roles = ["transcode"];
              n.caps.hardwareEncoderWorking = true;
            }
          }
          return Response.json(status);
        }
        return response;
      };
    });

    const drawer = await openNodeDrawer("attic");
    const weight = await within(drawer).findByLabelText("Share weight", {}, WAIT);
    await waitFor(() => expect(weight).toBeEnabled(), WAIT);
    expect(
      within(drawer).queryByRole("switch", { name: "Accept transcodes from other nodes" }),
    ).toBeNull();
  });

  it("explains why the private port is unavailable without a sharing switch", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (!path.endsWith("/cluster/nodes/n-den/control")) return response;
        const control = (await response.json()) as ClusterControl;
        control.capabilities = control.capabilities.map((cap) =>
          cap.key === "acceptRemoteTranscodes"
            ? { ...cap, reason: "private_port_unreachable" }
            : cap,
        );
        return Response.json(control);
      };
    });
    const drawer = within(await openNodeDrawer("den"));
    await drawer.findByText("Other nodes can't reach this node's private cluster port.", {}, WAIT);
    expect(drawer.queryByText("Accepting transcodes")).toBeNull();
    expect(drawer.queryByRole("switch", { name: "Accept transcodes from other nodes" })).toBeNull();
  });

  it("counts conversions without a total on a node that has no limit", async () => {
    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const response = await baseFetch(input, init);
        const path = new URL(String(input), "http://localhost").pathname;
        if (!path.endsWith("/cluster/")) return response;
        const status = (await response.json()) as ClusterStatus;
        for (const n of status.nodes ?? []) {
          if (n.id !== "n-den" || !n.caps.diagnostics) continue;
          n.caps.diagnostics.transcodes = 1;
          n.caps.diagnostics.transcodeCapacity = 0;
        }
        return Response.json(status);
      };
    });
    const row = await screen.findByRole("row", { name: /den/ }, WAIT);
    await within(row).findByText(/1 in use/, {}, WAIT);
    expect(within(row).queryByText(/slots/)).toBeNull();
    const drawer = within(await openNodeDrawer("den"));
    await drawer.findByText(/1 in use/, {}, WAIT);
    expect(drawer.queryByText(/1\/0 slots/)).toBeNull();
  });

  it("displays active remote encodes served for other nodes inside NodeDrawer", async () => {
    const consolePayload: ClusterConsole = {
      sampledAt: new Date().toISOString(),
      truncated: false,
      assignments: [
        {
          sessionId: "sess-remote-1",
          sourceNodeId: "n-source",
          encoderNodeId: "n-den",
          controllerNodeId: "n-source",
          generation: 1,
          encoder: "h264_videotoolbox",
          playback: {
            title: "Arrival",
            viewer: "Sam",
            video: "1080p H.264",
          },
        },
        {
          sessionId: "sess-local-1",
          sourceNodeId: "n-den",
          encoderNodeId: "n-den",
          controllerNodeId: "n-den",
          generation: 1,
          encoder: "h264_videotoolbox",
          playback: {
            title: "Local Film",
            viewer: "Alex",
            video: "720p H.264",
          },
        },
      ],
      events: [],
    };

    renderApp("/cluster?tab=nodes", { cluster: true }, (fake) => {
      const baseFetch = fake.fetch;
      fake.fetch = async (input, init) => {
        const path = new URL(String(input), "http://localhost").pathname;
        if (path.endsWith("/cluster/console")) {
          return Response.json(consolePayload);
        }
        return baseFetch(input, init);
      };
    });

    const drawer = await openNodeDrawer("den");
    await within(drawer).findByText("Transcodes for other nodes", {}, WAIT);
    expect(within(drawer).getByText("Arrival")).toBeInTheDocument();
    expect(within(drawer).getByText("Sam · From source-02")).toBeInTheDocument();
    expect(within(drawer).getByText("1080p H.264 · h264_videotoolbox")).toBeInTheDocument();
    expect(within(drawer).queryByText("Local Film")).toBeNull();
  });
});
