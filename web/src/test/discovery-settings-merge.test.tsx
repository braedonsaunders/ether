import { act, renderHook, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { apiFetch } from "../lib/api";
import { useDiscoverySettings } from "../pages/viewers/sections/WatchlistDefaults";

vi.mock("../lib/api", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../lib/api")>()),
  apiFetch: vi.fn(),
}));

it("preserves both tabs' changes when they save concurrently", async () => {
  let stored = { naturalSearch: false, checkHours: 6 };
  let initialLoads = 0;
  let refreshes = 0;
  let releaseRefreshes!: () => void;
  const refreshed = new Promise<void>((resolve) => {
    releaseRefreshes = resolve;
  });
  vi.mocked(apiFetch).mockImplementation(async (_url, opts) => {
    switch (opts?.method) {
      case "PATCH":
        stored = { ...stored, ...JSON.parse(opts.body as string) };
        break;
      case "PUT":
        stored = JSON.parse(opts.body as string);
        break;
      default:
        if (++initialLoads > 2) {
          const copy = structuredClone(stored);
          if (++refreshes === 2) releaseRefreshes();
          await refreshed;
          return copy as never;
        }
    }
    return structuredClone(stored) as never;
  });

  const language = renderHook(() => useDiscoverySettings());
  const watchlist = renderHook(() => useDiscoverySettings());
  await waitFor(() => {
    expect(language.result.current.draft).toBeTruthy();
    expect(watchlist.result.current.draft).toBeTruthy();
  });
  act(() => {
    language.result.current.setDraft({ ...language.result.current.draft!, naturalSearch: true });
    watchlist.result.current.setDraft({ ...watchlist.result.current.draft!, checkHours: 12 });
  });
  await act(async () => {
    await Promise.all([
      language.result.current.save("saved"),
      watchlist.result.current.save("saved"),
    ]);
  });

  expect(stored).toEqual({ naturalSearch: true, checkHours: 12 });
  expect(
    vi
      .mocked(apiFetch)
      .mock.calls.filter(([, opts]) => opts?.method === "PATCH")
      .map(([, opts]) => JSON.parse(opts?.body as string)),
  ).toEqual([{ naturalSearch: true }, { checkHours: 12 }]);
});
