import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import Me from "../pages/me/Me";
import SignInMethods from "../pages/me/SignInMethods";
import { autoSignInAllowed, signedOutURL, takeSSOReturn } from "../lib/sso";

function at(path: string) {
  window.history.replaceState(null, "", path);
}

function markAuto(on: boolean) {
  document.head.querySelector('meta[name="ether-sso"]')?.remove();
  if (!on) return;
  const meta = document.createElement("meta");
  meta.name = "ether-sso";
  meta.content = "auto";
  document.head.append(meta);
}

let assign: ReturnType<typeof vi.fn>;
let replace: ReturnType<typeof vi.fn>;

beforeEach(() => {
  assign = vi.fn();
  replace = vi.fn();
});

afterEach(() => {
  sessionStorage.clear();
  markAuto(false);
  vi.unstubAllGlobals();
  at("/");
});

function stubNavigation() {
  vi.stubGlobal("location", { ...window.location, assign, replace });
}

type Call = { url: string; body?: unknown; auth?: string };

function portalFetch(opts: { auto?: boolean; finish?: Response } = {}) {
  const calls: Call[] = [];
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const headers = (init?.headers ?? {}) as Record<string, string>;
    calls.push({
      url,
      body: init?.body ? JSON.parse(String(init.body)) : undefined,
      auth: headers.Authorization,
    });
    if (url.endsWith("/bootstrap"))
      return new Response(
        JSON.stringify({
          signInMethods: ["local"],
          redirectSignIn: [{ id: "ether.oidc", name: "Pocket ID", auto: opts.auto ?? false }],
        }),
      );
    if (url.endsWith("/auth/sign-in/ether.oidc/start"))
      return new Response(JSON.stringify({ url: "https://auth.example.com/authorize?x=1" }));
    if (url.endsWith("/auth/sign-in/finish"))
      return opts.finish ?? new Response(JSON.stringify({ token: "sso-grant" }));
    if (url.startsWith("/ether/api/web-player"))
      return new Response(JSON.stringify({ url: "/vela/#code=handoff" }));
    if (url.endsWith("/auth/sign-in/sign-out")) return new Response(JSON.stringify({ url: "" }));
    if (url.endsWith("/me/identities")) return new Response(JSON.stringify([]));
    if (url.endsWith("/me/contact-info"))
      return new Response(
        JSON.stringify({ email: "", discord: "", whatsapp: "", telegram: "", note: "" }),
      );
    if (url.endsWith("/me/reports")) return new Response(JSON.stringify({ plays: [] }));
    return new Response(JSON.stringify({ id: 7, username: "viewer1", title: "Viewer One" }));
  });
  vi.stubGlobal("fetch", fetchMock);
  return calls;
}

it("only lets a marked page without ?local=1 sign in by itself, once per few minutes", () => {
  at("/ether/me");
  expect(autoSignInAllowed()).toBe(false);
  markAuto(true);
  expect(autoSignInAllowed()).toBe(true);
  at("/ether/me?local=1");
  expect(autoSignInAllowed()).toBe(false);
  at("/ether/me");
  sessionStorage.setItem("ether-sso-auto", String(Date.now()));
  expect(autoSignInAllowed()).toBe(false);
  sessionStorage.setItem("ether-sso-auto", String(Date.now() - 6 * 60 * 1000));
  expect(autoSignInAllowed()).toBe(true);
});

it("reads the provider's answer from the fragment and removes it", () => {
  at("/ether/me?open=vela#sso=abc");
  expect(takeSSOReturn()).toEqual({ handle: "abc", error: undefined });
  expect(window.location.hash).toBe("");
  expect(window.location.search).toBe("?open=vela");
  at("/ether/?local=1#sso_error=cancelled");
  expect(takeSSOReturn().error).toBe("cancelled");
});

it("signs out to the local form, not back into the web player", () => {
  at("/ether/me?open=jellyfin");
  expect(signedOutURL()).toBe("/ether/me?local=1");
});

it("goes straight to the provider when a web player sent the browser (?sso=<plugin>)", async () => {
  at("/ether/me?open=vela&sso=ether.oidc");
  stubNavigation();
  const calls = portalFetch();
  render(
    <MemoryRouter initialEntries={["/me"]}>
      <Me />
    </MemoryRouter>,
  );
  await waitFor(() =>
    expect(assign).toHaveBeenCalledWith("https://auth.example.com/authorize?x=1"),
  );
  const start = calls.find((c) => c.url.endsWith("/auth/sign-in/ether.oidc/start"));
  expect(start?.body).toEqual({ surface: "viewer-portal", open: "vela" });
  // A click-through is not an automatic attempt.
  expect(sessionStorage.getItem("ether-sso-auto")).toBeNull();
});

it("starts automatically only on a marked page and never after ?local=1", async () => {
  at("/ether/me?local=1");
  markAuto(true);
  stubNavigation();
  portalFetch({ auto: true });
  render(
    <MemoryRouter initialEntries={["/me"]}>
      <Me />
    </MemoryRouter>,
  );
  expect(await screen.findByRole("button", { name: "Sign in with Pocket ID" })).toBeInTheDocument();
  expect(assign).not.toHaveBeenCalled();
});

it("finishes the sign-in and hands the session to the web player", async () => {
  at("/ether/me?open=vela#sso=handle-1");
  stubNavigation();
  const calls = portalFetch();
  render(
    <MemoryRouter initialEntries={["/me"]}>
      <Me />
    </MemoryRouter>,
  );
  await waitFor(() =>
    expect(replace).toHaveBeenCalledWith(`${window.location.origin}/vela/#code=handoff`),
  );
  const finish = calls.find((c) => c.url.endsWith("/auth/sign-in/finish"));
  expect(finish?.body).toEqual({ handle: "handle-1", surface: "viewer-portal" });
  const player = calls.find((c) => c.url.startsWith("/ether/api/web-player"));
  expect(player?.url).toBe("/ether/api/web-player?app=vela");
  expect(player?.auth).toBe("Bearer sso-grant");
  expect(sessionStorage.getItem("ether.viewerPortal")).toBe("sso-grant");
});

it("explains an account that isn't linked and keeps the local form", async () => {
  at("/ether/me#sso=handle-2");
  stubNavigation();
  portalFetch({
    finish: new Response(JSON.stringify({ error: { code: "not_linked" } }), { status: 403 }),
  });
  render(
    <MemoryRouter initialEntries={["/me"]}>
      <Me />
    </MemoryRouter>,
  );
  expect(await screen.findByText(/That Pocket ID account has no access here/)).toBeInTheDocument();
  expect(screen.getByLabelText("Username")).toBeInTheDocument();
  expect(assign).not.toHaveBeenCalled();
  expect(new URL(document.URL).search).toBe("?local=1");
});

it("links the provider account from Sign-in methods and removes it again", async () => {
  at("/ether/me/account");
  stubNavigation();
  let identities: { id: number; provider: string; display: string }[] = [];
  const calls: Call[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string, init?: RequestInit) => {
      const headers = (init?.headers ?? {}) as Record<string, string>;
      calls.push({
        url,
        body: init?.body ? JSON.parse(String(init.body)) : undefined,
        auth: headers.Authorization,
      });
      if (url.endsWith("/identities")) return new Response(JSON.stringify({ identities }));
      if (url.endsWith("/devices")) return new Response(JSON.stringify({ devices: [] }));
      if (url.endsWith("/me/sign-in/ether.oidc/link"))
        return new Response(JSON.stringify({ url: "https://auth.example.com/authorize?link=1" }));
      if (url.endsWith("/me/sign-in/unlink")) {
        identities = [];
        return new Response(JSON.stringify({ ok: true }));
      }
      return new Response(JSON.stringify({}));
    }),
  );
  const { unmount } = render(
    <SignInMethods
      base="/me"
      token="viewer"
      sso={[{ id: "ether.oidc", name: "Pocket ID", auto: false }]}
    />,
  );
  fireEvent.click(await screen.findByRole("button", { name: "Link Pocket ID account" }));
  await waitFor(() =>
    expect(assign).toHaveBeenCalledWith("https://auth.example.com/authorize?link=1"),
  );
  expect(calls.find((c) => c.url.endsWith("/me/sign-in/ether.oidc/link"))?.auth).toBe(
    "Bearer viewer",
  );
  expect(sessionStorage.getItem("ether.sso-link")).toBe("1");
  unmount();

  identities = [{ id: 9, provider: "plugin:ether.oidc", display: "viewer1" }];
  render(
    <SignInMethods
      base="/me"
      token="viewer"
      sso={[{ id: "ether.oidc", name: "Pocket ID", auto: false }]}
    />,
  );
  expect(await screen.findByText("viewer1")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Link Pocket ID account" })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Remove" }));
  await waitFor(() =>
    expect(calls.find((c) => c.url.endsWith("/me/sign-in/unlink"))?.body).toEqual({}),
  );
});

it("never offers linking on a viewer the owner manages", async () => {
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      if (url.endsWith("/identities")) return new Response(JSON.stringify({ identities: [] }));
      if (url.endsWith("/devices")) return new Response(JSON.stringify({ devices: [] }));
      return new Response(JSON.stringify({}));
    }),
  );
  render(
    <SignInMethods
      base="/users/22"
      token="owner"
      owner
      sso={[{ id: "ether.oidc", name: "Pocket ID", auto: false }]}
    />,
  );
  expect(await screen.findByText("No sign-in method yet")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Link Pocket ID account" })).not.toBeInTheDocument();
});
