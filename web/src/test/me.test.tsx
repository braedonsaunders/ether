import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { MemoryRouter, useLocation, useNavigate } from "react-router-dom";
import Me from "../pages/me/Me";

afterEach(() => {
  sessionStorage.clear();
  vi.unstubAllGlobals();
});

/** The address bar and the browser's Back button. */
function Browser() {
  const navigate = useNavigate();
  return (
    <>
      <output data-testid="address">{useLocation().pathname}</output>
      <button onClick={() => void navigate(-1)}>Browser back</button>
    </>
  );
}

/** Tests render the wide layout; a phone shows one account screen at a time. */
function onAPhone() {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: query.includes("max-width"),
    addEventListener: () => {},
    removeEventListener: () => {},
  }));
}

function renderPortal(path = "/me") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <Me />
      <Browser />
    </MemoryRouter>,
  );
}

function portalFetch(extra?: (url: string, init?: RequestInit) => Response | undefined) {
  return vi.fn(async (url: string, init?: RequestInit) => {
    const hit = extra?.(url, init);
    if (hit) return hit;
    if (url.endsWith("/bootstrap"))
      return new Response(JSON.stringify({ signInMethods: ["local", "plex"], version: "1" }));
    if (url.endsWith("/login"))
      return new Response(JSON.stringify({ token: "viewer-grant" }), { status: 200 });
    if (url.endsWith("/me/contact-info"))
      return new Response(
        JSON.stringify({ email: "", discord: "", whatsapp: "", telegram: "", note: "" }),
      );
    if (url.endsWith("/me/reports")) return new Response(JSON.stringify({ plays: [] }));
    if (url.endsWith("/me/watch-together"))
      return new Response(JSON.stringify({ available: false, rooms: [] }));
    if (url.endsWith("/me/kids")) return new Response(JSON.stringify({ kids: [] }));
    if (url.endsWith("/me/content-guide"))
      return new Response(JSON.stringify({ contentGuideAvailable: false }));
    if (url.endsWith("/quickconnect"))
      return new Response(JSON.stringify({ ok: true, device: "Living Room", app: "jellyfin" }));
    return new Response(JSON.stringify({ id: 1, username: "alice", title: "Alice" }));
  });
}

async function choosePassword() {
  fireEvent.click(await screen.findByRole("radio", { name: "Username & password" }));
}

it("explains an unknown client address on the viewer sign-in page", async () => {
  vi.stubGlobal(
    "fetch",
    portalFetch((url) =>
      url.endsWith("/login")
        ? Response.json({ error: { code: "client_address_unknown" } }, { status: 401 })
        : undefined,
    ),
  );
  renderPortal();
  await choosePassword();
  fireEvent.change(screen.getByLabelText("Username"), { target: { value: "alice" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: "test-password" } });
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "Ether couldn’t tell where this sign-in came from. Ask the server owner to add the reverse proxy to the trusted proxy list.",
  );
});

it("shows a sign-in toggle and asks for a password only for that method", async () => {
  vi.stubGlobal("fetch", portalFetch());
  renderPortal();
  expect(await screen.findByRole("radio", { name: "Sign in with Plex" })).toBeChecked();
  expect(screen.queryByLabelText("Username")).not.toBeInTheDocument();
  await choosePassword();
  expect(screen.getByLabelText("Username")).toBeInTheDocument();
  expect(screen.getByLabelText("Password")).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Sign in with Plex" })).not.toBeInTheDocument();
});

it("offers only the sign-in methods this server configured", async () => {
  vi.stubGlobal(
    "fetch",
    portalFetch(() => undefined),
  );
  const fetchMock = vi.fn(async (url: string) => {
    if (url.endsWith("/bootstrap"))
      return new Response(JSON.stringify({ signInMethods: ["plex"], version: "1" }));
    return new Response(JSON.stringify({}));
  });
  vi.stubGlobal("fetch", fetchMock);
  renderPortal();
  expect(await screen.findByRole("button", { name: "Sign in with Plex" })).toBeInTheDocument();
  expect(screen.queryByRole("radio")).not.toBeInTheDocument();
  expect(screen.queryByLabelText("Username")).not.toBeInTheDocument();
});

it("keeps owner-only Plex sign-in out of the viewer portal", async () => {
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/bootstrap"))
        return new Response(
          JSON.stringify({ signInMethods: ["local", "plex"], viewerSignInMethods: ["local"] }),
        );
    }),
  );
  renderPortal();
  expect(await screen.findByLabelText("Username")).toBeInTheDocument();
  expect(screen.queryByText("Sign in with Plex")).not.toBeInTheDocument();
});

it("uses a separate portal credential to approve a device", async () => {
  const fetchMock = portalFetch((url, init) => {
    if (url.endsWith("/quickconnect")) {
      expect((init?.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
      return new Response(JSON.stringify({ ok: true, device: "Living Room", app: "jellyfin" }));
    }
    return undefined;
  });
  vi.stubGlobal("fetch", fetchMock);
  renderPortal();
  await choosePassword();
  fireEvent.change(screen.getByLabelText("Username"), { target: { value: "alice" } });
  fireEvent.change(screen.getByLabelText("Password"), { target: { value: "secret" } });
  fireEvent.click(screen.getByRole("button", { name: "Sign in" }));
  const code = await screen.findByLabelText("Enter the code shown on your TV");
  fireEvent.change(code, { target: { value: "abc-123" } });
  expect(await screen.findByRole("heading", { name: "Device approved" })).toBeInTheDocument();
  expect(screen.getByText("Jellyfin on Living Room")).toBeInTheDocument();
  expect(document.querySelector("svg.ether-approve-pop")).toHaveClass("h-40", "w-40");
  const [, options] = fetchMock.mock.calls.find(([url]) => String(url).endsWith("/quickconnect"))!;
  expect((options?.headers as Record<string, string>)["X-Ether-Request"]).toBe("1");
  expect((options?.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
  expect(JSON.parse(String(options?.body))).toEqual({ code: "ABC123" });
  expect(localStorage.getItem("ether.viewerPortal")).toBeNull();
  expect(screen.queryByText("Favorites in Plex")).not.toBeInTheDocument();
  expect(screen.queryByText("Not interested")).not.toBeInTheDocument();
  expect(screen.queryByText("Browser push")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "Account" }));
  fireEvent.click(screen.getByRole("button", { name: "Devices" }));
  expect(screen.getByRole("heading", { name: "Devices" })).toBeInTheDocument();
});

it("lets a Plex-signed-in viewer set a password and create an app password", async () => {
  sessionStorage.setItem("ether.viewerPortal", "plex-portal-grant");
  const fetchMock = portalFetch((url, init) => {
    if (url.endsWith("/me/apps")) {
      expect((init?.headers as Record<string, string>).Authorization).toBe(
        "Bearer plex-portal-grant",
      );
      return new Response(JSON.stringify({ apps: ["jellyfin", "emby", "silo"] }));
    }
    if (url.endsWith("/me/apps/jellyfin") && init?.method === "POST") {
      expect((init?.headers as Record<string, string>).Authorization).toBe(
        "Bearer plex-portal-grant",
      );
      return new Response(
        JSON.stringify({
          surface: "jellyfin",
          url: "https://ether.example/jellyfin",
          username: "alice",
          password: "ethg_app_password_secret",
          qr: "data:image/png;base64,AA==",
        }),
      );
    }
    if (url.endsWith("/me/identities")) {
      return new Response(
        JSON.stringify({ identities: [{ id: 1, provider: "plex", display: "alice" }] }),
      );
    }
    if (url.endsWith("/me/devices")) {
      return new Response(JSON.stringify({ devices: [] }));
    }
    return undefined;
  });
  vi.stubGlobal("fetch", fetchMock);
  renderPortal();
  expect(await screen.findByRole("heading", { name: "Connect apps" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "Account" }));
  fireEvent.click(await screen.findByRole("button", { name: "Set password" }));
  expect(screen.getByRole("textbox", { name: "Username" })).toBeInTheDocument();
  expect(screen.queryByLabelText("Current password")).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Connected accounts" }));
  expect(screen.getByRole("heading", { name: "Plex" })).toBeInTheDocument();
  expect(screen.queryByRole("button", { name: "Connect Plex" })).not.toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "TV & apps" }));
  fireEvent.click(await screen.findByRole("button", { name: "Jellyfin" }));
  const appDrawer = await screen.findByRole("dialog", { name: "Jellyfin" });
  fireEvent.click(within(appDrawer).getByRole("button", { name: "Create connection" }));
  expect(await screen.findByDisplayValue("https://ether.example/jellyfin")).toBeInTheDocument();
  expect(screen.getByDisplayValue("alice")).toBeInTheDocument();
  expect(screen.getByDisplayValue("ethg_app_password_secret")).toBeInTheDocument();
});

it("keeps the portal usable when contact info and recent plays are malformed", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/me/apps")) return new Response(JSON.stringify({ apps: ["jellyfin"] }));
      if (url.endsWith("/me/contact-info")) return new Response(JSON.stringify({ note: null }));
      if (url.endsWith("/me/reports")) return new Response(JSON.stringify({ plays: [null] }));
      return undefined;
    }),
  );
  renderPortal("/me/account/profile");
  expect(await screen.findByRole("heading", { name: "Your contact info" })).toBeInTheDocument();
  expect(
    await screen.findByText("The request could not be completed. Try again."),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "Help" }));
  expect(await screen.findByText("Couldn't load your recent plays.")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "TV & apps" }));
  expect(await screen.findByRole("heading", { name: "Connect apps" })).toBeInTheDocument();
});

it("explains a code that was already used", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/quickconnect"))
        return new Response(
          JSON.stringify({ error: { code: "used", message: "code already used" } }),
          { status: 400 },
        );
      return undefined;
    }),
  );
  renderPortal();
  fireEvent.change(await screen.findByLabelText("Enter the code shown on your TV"), {
    target: { value: "ABCDEF" },
  });
  expect(
    await screen.findByText(
      "This code has already been used to sign in a device. If the TV still isn't signed in, start again on the TV to get a new code.",
    ),
  ).toBeInTheDocument();
  expect(screen.queryByText(/Check the code on your TV/)).not.toBeInTheDocument();
});

it("explains an expired code and lets the viewer approve another device", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/quickconnect"))
        return new Response(
          JSON.stringify({ error: { code: "expired", message: "code expired" } }),
          {
            status: 400,
          },
        );
      return undefined;
    }),
  );
  renderPortal();
  fireEvent.change(await screen.findByLabelText("Enter the code shown on your TV"), {
    target: { value: "ABCDEF" },
  });
  expect(
    await screen.findByText("That code has expired. Get a new one on your TV and try again."),
  ).toBeInTheDocument();
});

it("keeps invite onboarding ahead of TV approval across a reload", async () => {
  window.history.replaceState(null, "", "/ether/me#invite=secret-invite");
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/bootstrap"))
      return new Response(
        JSON.stringify({ signInMethods: ["local", "plex"], serverName: "Verse", version: "1" }),
      );
    if (url.endsWith("/invite/redeem")) {
      expect(JSON.parse(String(init?.body))).toEqual({ secret: "secret-invite" });
      return new Response(JSON.stringify({ token: "viewer-grant" }));
    }
    if (url.endsWith("/me/password")) {
      expect((init?.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
      expect(JSON.parse(String(init?.body))).toEqual({
        username: "samrivera",
        password: "a-long-enough-password",
      });
      return new Response(JSON.stringify({ ok: true }));
    }
    return new Response(
      JSON.stringify({ id: 1, username: "", title: "Sam Rivera", needsSignInSetup: true }),
    );
  });
  vi.stubGlobal("fetch", fetchMock);
  const first = renderPortal();
  expect(window.location.hash).toBe("");
  expect(
    await screen.findByText(
      "You were invited to watch on this server. Accept to create your account.",
    ),
  ).toBeInTheDocument();
  // An invite link is only an invite: no sign-in choices until the viewer asks.
  expect(screen.queryByRole("radio")).not.toBeInTheDocument();
  expect(screen.queryByLabelText("Password")).not.toBeInTheDocument();
  expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith("/invite/redeem"))).toBe(false);

  fireEvent.click(screen.getByRole("button", { name: "Accept invite" }));
  expect(await screen.findByRole("heading", { name: "Choose your password" })).toBeInTheDocument();
  expect(sessionStorage.getItem("ether.viewerPortal")).toBe("viewer-grant");
  expect(screen.queryByLabelText("Enter the code shown on your TV")).not.toBeInTheDocument();
  first.unmount();
  renderPortal();
  expect(screen.queryByLabelText("Enter the code shown on your TV")).not.toBeInTheDocument();
  expect(await screen.findByLabelText("Username")).toHaveValue("samrivera");
  fireEvent.change(screen.getByLabelText("New password"), {
    target: { value: "a-long-enough-password" },
  });
  expect(screen.getByRole("button", { name: "Save and continue" })).toBeDisabled();
  fireEvent.change(screen.getByLabelText("Confirm new password"), {
    target: { value: "a-long-enough-password" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Save and continue" }));
  expect(
    await screen.findByText("All set. Next time, sign in with samrivera and your password."),
  ).toBeInTheDocument();
  expect(await screen.findByLabelText("Enter the code shown on your TV")).toBeInTheDocument();
  // The accepted invite is not listed as a way to sign in.
  expect(screen.queryByText("Joined with an invite link")).not.toBeInTheDocument();
  window.history.replaceState(null, "", "/");
});

it("renders Watch together on the TV & apps tab when available", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/me/apps")) return new Response(JSON.stringify({ apps: ["jellyfin"] }));
      if (url.endsWith("/me/watch-together")) {
        return new Response(
          JSON.stringify({
            available: true,
            webUrl: "https://ether.example/jellyfin/web/",
            rooms: [{ name: "Friday movie night", state: "playing", members: 3 }],
          }),
        );
      }
      return undefined;
    }),
  );
  renderPortal("/me/apps");
  expect(await screen.findByRole("heading", { name: "Watch together" })).toBeInTheDocument();
  expect(screen.getByRole("link", { name: "Open Jellyfin Web" })).toHaveAttribute(
    "href",
    "https://ether.example/jellyfin/web/",
  );
  expect(screen.getByText("Friday movie night")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "Account" }));
  expect(screen.queryByRole("heading", { name: "Watch together" })).not.toBeInTheDocument();
});

it("edits the viewer profile from the Account tab", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  const fetchMock = portalFetch((url, init) => {
    if (url.endsWith("/me/profile") && init?.method === "PUT") {
      expect((init.headers as Record<string, string>).Authorization).toBe("Bearer viewer-grant");
      expect(JSON.parse(String(init.body))).toEqual({ name: "Alice Smith" });
      return new Response(JSON.stringify({ name: "Alice Smith" }));
    }
    return undefined;
  });
  vi.stubGlobal("fetch", fetchMock);
  renderPortal("/me/account/profile");
  fireEvent.click(await screen.findByRole("button", { name: "Edit profile" }));
  const dialog = await screen.findByRole("dialog", { name: "Edit profile" });
  const input = within(dialog).getByLabelText("Display name");
  fireEvent.change(input, { target: { value: "Alice Smith" } });
  fireEvent.click(within(dialog).getByRole("button", { name: "Save" }));
  await waitFor(() =>
    expect(screen.getByRole("heading", { level: 1, name: "Alice Smith" })).toBeInTheDocument(),
  );
});

it("shows My kids and Parents Guide limits on the Account tab", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/me/kids")) {
        return new Response(
          JSON.stringify({
            kids: [
              {
                id: 3,
                name: "The Kids",
                age: "family",
                rating: "PG",
                playing: [
                  { title: "The Red Turtle", state: "playing", app: "jellyfin", device: "TV" },
                ],
              },
            ],
          }),
        );
      }
      if (url.endsWith("/me/content-guide")) {
        return new Response(
          JSON.stringify({
            contentGuideAvailable: true,
            contentGuideEnabled: false,
            contentGuideMax: {},
            contentGuideUnknown: "allow",
          }),
        );
      }
      return undefined;
    }),
  );
  renderPortal("/me/account");
  fireEvent.click(await screen.findByRole("button", { name: /My Parents Guide limits/ }));
  expect(screen.getByRole("switch", { name: "Use Parents Guide limits" })).toBeInTheDocument();
  fireEvent.click(await screen.findByRole("button", { name: /My kids/ }));
  expect(screen.getByRole("heading", { name: "My kids" })).toBeInTheDocument();
  expect(screen.getByText("The Kids")).toBeInTheDocument();
  expect(screen.getByText("Watching now: The Red Turtle")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("tab", { name: "TV & apps" }));
  expect(screen.queryByRole("heading", { name: "My kids" })).not.toBeInTheDocument();
});

it("supports URL-backed subtab selection and keyboard focus movement", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal("fetch", portalFetch());
  renderPortal("/me/help");
  const helpTab = await screen.findByRole("tab", { name: "Help" });
  expect(helpTab).toHaveAttribute("aria-selected", "true");
  expect(screen.getByRole("heading", { name: "Report a problem" })).toBeInTheDocument();
  helpTab.focus();
  fireEvent.keyDown(helpTab, { key: "ArrowLeft" });
  expect(screen.getByRole("tab", { name: "Account" })).toHaveFocus();
  fireEvent.keyDown(screen.getByRole("tab", { name: "Account" }), { key: "Home" });
  expect(screen.getByRole("tab", { name: "TV & apps" })).toHaveFocus();
  fireEvent.click(screen.getByRole("tab", { name: "Account" }));
  expect(screen.getByRole("tabpanel", { name: "Account" })).toBeInTheDocument();
  for (const name of [
    /^Profile/,
    /^(Change|Set) password$/,
    "Devices",
    "Connected accounts",
    "Sign out",
  ])
    expect(screen.getByRole("button", { name })).toBeInTheDocument();
});

it("opens an account screen at its own address and returns focus on the way back", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  onAPhone();
  vi.stubGlobal(
    "fetch",
    portalFetch((url) =>
      url.endsWith("/me/identities")
        ? new Response(JSON.stringify({ identities: [], hasPassword: true }))
        : undefined,
    ),
  );
  renderPortal("/me/account");
  fireEvent.click(await screen.findByRole("button", { name: "Change password" }));
  expect(screen.getByTestId("address")).toHaveTextContent("/me/account/password");
  expect(screen.getByRole("region", { name: "Change password" })).toHaveFocus();

  fireEvent.click(screen.getByRole("button", { name: "Browser back" }));
  expect(screen.getByTestId("address")).toHaveTextContent(/^\/me\/account$/);
  expect(screen.getByRole("button", { name: "Change password" })).toHaveFocus();

  fireEvent.click(screen.getByRole("button", { name: "Devices" }));
  fireEvent.click(screen.getByRole("button", { name: "Account" }));
  expect(screen.getByRole("button", { name: "Devices" })).toHaveFocus();
});

it("stands the list beside the open screen on a wide window", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal("fetch", portalFetch());
  renderPortal("/me/account");
  expect(await screen.findByRole("button", { name: "Edit profile" })).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Devices" }));
  expect(screen.getByRole("heading", { name: "Devices" })).toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Devices" })).toHaveAttribute("aria-current", "page");
});

it("names the reason for signing in only when a TV's code brought the viewer here", async () => {
  vi.stubGlobal("fetch", portalFetch());
  const plain = renderPortal("/me/account/password");
  expect(await screen.findByRole("heading", { name: "Sign in to Ether" })).toBeInTheDocument();
  plain.unmount();
  renderPortal("/me?code=k7p-4qx");
  expect(await screen.findByRole("heading", { name: "Approve a TV" })).toBeInTheDocument();
  expect(screen.getByText("Sign in to approve the TV showing K7P4QX.")).toBeInTheDocument();
});

it("signs out from the Account tab", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  vi.stubGlobal("fetch", portalFetch());
  renderPortal("/me/account");
  await screen.findByRole("tab", { name: "Account" });
  fireEvent.click(screen.getByRole("button", { name: "Sign out" }));
  expect(await screen.findByRole("heading", { name: "Sign in to Ether" })).toBeInTheDocument();
  expect(sessionStorage.getItem("ether.viewerPortal")).toBeNull();
});

it("reports a problem with one of the recent plays", async () => {
  sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
  const sent: unknown[] = [];
  vi.stubGlobal(
    "fetch",
    portalFetch((url, init) => {
      if (!url.endsWith("/me/reports")) return undefined;
      if (init?.method === "POST") {
        sent.push(JSON.parse(String(init.body)));
        return new Response(null, { status: 204 });
      }
      return new Response(
        JSON.stringify({
          plays: [{ playId: "p1", title: "Arrival", started: 1000, reported: sent.length > 0 }],
        }),
      );
    }),
  );
  renderPortal("/me/help");
  fireEvent.click(await screen.findByRole("button", { name: "Report Arrival" }));
  const drawer = await screen.findByRole("dialog", { name: "Report a problem" });
  fireEvent.click(within(drawer).getByLabelText("Reason"));
  fireEvent.click(await screen.findByRole("option", { name: "Won't play" }));
  fireEvent.click(within(drawer).getByRole("button", { name: "Send report" }));
  expect(await screen.findByText("Reported")).toBeInTheDocument();
  expect(sent).toEqual([{ playId: "p1", reason: "broken", note: "" }]);
});

it("calls the signed-out page Sign in and explains each method", async () => {
  vi.stubGlobal("fetch", portalFetch());
  renderPortal();
  expect(await screen.findByRole("heading", { name: "Sign in to Ether" })).toBeInTheDocument();
  expect(screen.getByText("Use the Plex account this server is shared with.")).toBeInTheDocument();
  await choosePassword();
  expect(
    screen.getByText("Use the same username and password as your Jellyfin or Emby apps."),
  ).toBeInTheDocument();
});

it("keeps Approve a TV when a TV code is in the link", async () => {
  vi.stubGlobal("fetch", portalFetch());
  renderPortal("/me?code=ABC123");
  expect(await screen.findByRole("heading", { name: "Approve a TV" })).toBeInTheDocument();
});

it("waits for Ether to start instead of saying there is no sign-in method", async () => {
  let ready = false;
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/startup-status")) return new Response(JSON.stringify({ ready }));
      if (url.endsWith("/bootstrap") && !ready) return new Response("", { status: 503 });
    }),
  );
  renderPortal();
  expect(
    await screen.findByText("Ether is starting. This page continues by itself in a moment."),
  ).toBeInTheDocument();
  expect(
    screen.queryByText("No sign-in method is available. Contact the server owner."),
  ).not.toBeInTheDocument();
  ready = true;
  expect(
    await screen.findByRole("radio", { name: "Sign in with Plex" }, { timeout: 5000 }),
  ).toBeChecked();
}, 10000);

it("shows an error with Try again when Ether is ready but the page can't load", async () => {
  let blocked = true;
  let asked = 0;
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/startup-status")) return new Response(JSON.stringify({ ready: true }));
      if (url.endsWith("/bootstrap")) {
        asked++;
        if (blocked) return new Response("", { status: 403 });
      }
    }),
  );
  renderPortal();
  expect(await screen.findByRole("alert")).toHaveTextContent(
    "The request could not be completed. Try again.",
  );
  expect(asked).toBe(2);
  expect(
    screen.queryByText("Ether is starting. This page continues by itself in a moment."),
  ).not.toBeInTheDocument();
  blocked = false;
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  expect(await screen.findByRole("radio", { name: "Sign in with Plex" })).toBeChecked();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("shows no error when Ether gets ready between the two questions", async () => {
  let asked = 0;
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/startup-status")) return new Response(JSON.stringify({ ready: true }));
      if (url.endsWith("/bootstrap") && ++asked === 1) return new Response("", { status: 503 });
    }),
  );
  renderPortal();
  expect(await screen.findByRole("radio", { name: "Sign in with Plex" })).toBeChecked();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("shows the error, not that Ether is starting, when something in between refuses both questions", async () => {
  for (const status of [401, 403, 404]) {
    vi.stubGlobal(
      "fetch",
      portalFetch((url) => {
        if (url.endsWith("/startup-status") || url.endsWith("/bootstrap"))
          return new Response("", { status });
      }),
    );
    const page = renderPortal();
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "The request could not be completed. Try again.",
    );
    expect(screen.queryByText(/^Ether is starting/)).not.toBeInTheDocument();
    page.unmount();
  }
});

it("waits while a proxy finds no Ether behind it", async () => {
  vi.stubGlobal(
    "fetch",
    portalFetch((url) => {
      if (url.endsWith("/startup-status") || url.endsWith("/bootstrap"))
        return new Response("", { status: 502 });
    }),
  );
  renderPortal();
  expect(await screen.findByText(/^Ether is starting/)).toBeInTheDocument();
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});
