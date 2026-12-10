import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";
import { contactLinks, hasContact } from "../lib/contact";
import Me from "../pages/me/Me";
import { calls, renderApp } from "./harness";

const WAIT = { timeout: 4000 };

beforeAll(async () => {
  await import("../pages/settings/pages");
});

afterEach(() => sessionStorage.clear());

const OWNER = {
  email: "owner@example.com",
  discord: "owner.d",
  whatsapp: "+1 555 123-4567",
  telegram: "@owner_tg",
  otherUrl: "https://status.example.com/",
  otherLabel: "Status page",
  note: "Message me if something doesn't play",
};

describe("contact links", () => {
  it("builds only safe links and keeps a Discord username as text", () => {
    const links = contactLinks({
      ...OWNER,
      discord: "owner.d",
    });
    expect(links.map((l) => [l.kind, l.href])).toEqual([
      ["email", "mailto:owner@example.com"],
      ["discord", undefined],
      ["whatsapp", "https://wa.me/15551234567"],
      ["telegram", "https://t.me/owner_tg"],
      ["other", "https://status.example.com/"],
    ]);
    expect(contactLinks({ discord: "https://discord.gg/abcdef" })[0]?.href).toBe(
      "https://discord.gg/abcdef",
    );
    expect(contactLinks({ telegram: "https://t.me/owner_tg" })[0]?.href).toBe(
      "https://t.me/owner_tg",
    );
    expect(contactLinks({ whatsapp: "https://wa.me/15551234567" })[0]?.href).toBe(
      "https://wa.me/15551234567",
    );
    const unsafe = contactLinks({
      email: "javascript:alert(1)",
      discord: "javascript:alert(1)",
      whatsapp: "javascript:alert(1)",
      telegram: "javascript:alert(1)",
      otherUrl: "javascript:alert(1)",
    });
    expect(unsafe).toEqual([]);
    expect(hasContact({})).toBe(false);
    expect(hasContact({ note: "  " })).toBe(false);
    expect(hasContact({ note: "Hi" })).toBe(true);
  });
});

type Handler = (url: string, init?: RequestInit) => Response | undefined;

function portal(ownerContact: Record<string, string>, extra?: Handler) {
  return vi.fn(async (url: string, init?: RequestInit) => {
    const hit = extra?.(url, init);
    if (hit) return hit;
    if (url.endsWith("/bootstrap"))
      return new Response(JSON.stringify({ viewerSignInMethods: ["local"] }));
    if (url.endsWith("/me/owner-contact"))
      return new Response(JSON.stringify({ contact: ownerContact }));
    if (url.endsWith("/me/contact-info"))
      return new Response(
        JSON.stringify({ email: "", discord: "", whatsapp: "", telegram: "", note: "" }),
      );
    if (url.endsWith("/api/me"))
      return new Response(JSON.stringify({ id: 1, username: "alice", needsSignInSetup: false }));
    return new Response(JSON.stringify({}));
  });
}

describe("viewer portal", () => {
  it("shows the Server owner card with safe links once signed in", async () => {
    sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
    vi.stubGlobal("fetch", portal(OWNER));
    render(<Me />);
    const heading = await screen.findByRole("heading", { name: "Server owner" });
    const card = heading.closest("section")!;
    expect(within(card).getByText("Message me if something doesn't play")).toBeVisible();
    expect(within(card).getByRole("link", { name: "owner@example.com" })).toHaveAttribute(
      "href",
      "mailto:owner@example.com",
    );
    expect(within(card).getByRole("link", { name: "+1 555 123-4567" })).toHaveAttribute(
      "href",
      "https://wa.me/15551234567",
    );
    expect(within(card).getByRole("link", { name: "@owner_tg" })).toHaveAttribute(
      "href",
      "https://t.me/owner_tg",
    );
    expect(within(card).getByRole("link", { name: "Status page" })).toHaveAttribute(
      "href",
      "https://status.example.com/",
    );
    expect(within(card).getByText("owner.d")).toBeVisible();
    expect(within(card).getByRole("button", { name: "Copy: Discord" })).toBeVisible();
  });

  it("hides the Server owner card when the owner set nothing", async () => {
    sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
    vi.stubGlobal("fetch", portal({}));
    render(<Me />);
    expect(await screen.findByRole("heading", { name: "Your contact info" })).toBeVisible();
    expect(screen.queryByRole("heading", { name: "Server owner" })).toBeNull();
  });

  it("adds the owner's links where sign-in says to contact the owner", async () => {
    const fetchMock = portal({ email: "owner@example.com" }, (url) =>
      url.endsWith("/bootstrap") ? new Response(JSON.stringify({ signInMethods: [] })) : undefined,
    );
    vi.stubGlobal("fetch", fetchMock);
    render(<Me />);
    expect(
      await screen.findByText("No sign-in method is available. Contact the server owner."),
    ).toBeVisible();
    expect(await screen.findByRole("link", { name: "owner@example.com" })).toHaveAttribute(
      "href",
      "mailto:owner@example.com",
    );
    const contactCall = fetchMock.mock.calls.find(([url]) => url.endsWith("/me/owner-contact"));
    expect(new Headers(contactCall?.[1]?.headers).get("Authorization")).toBeNull();
  });

  it("saves the viewer's own contact info and explains who sees it", async () => {
    sessionStorage.setItem("ether.viewerPortal", "viewer-grant");
    const fetchMock = portal({}, (url, init) => {
      if (url.endsWith("/me/contact-info") && init?.method === "PUT") {
        const body = JSON.parse(String(init.body)) as Record<string, string>;
        if (body.email === "nope")
          return new Response(
            JSON.stringify({
              error: { code: "validation", fields: [{ field: "email", message: "bad" }] },
            }),
            { status: 400 },
          );
        return new Response(JSON.stringify(body));
      }
    });
    vi.stubGlobal("fetch", fetchMock);
    render(<Me />);
    const heading = await screen.findByRole("heading", { name: "Your contact info" });
    const section = heading.closest("section")!;
    expect(within(section).getByText("Only the server owner sees this.")).toBeVisible();
    const email = await within(section).findByLabelText("Email");
    fireEvent.change(email, { target: { value: "nope" } });
    fireEvent.click(within(section).getByRole("button", { name: "Save" }));
    expect(
      await within(section).findByText("Enter an email address like name@example.com."),
    ).toBeVisible();
    fireEvent.change(email, { target: { value: "alice@example.com" } });
    fireEvent.change(within(section).getByLabelText("Telegram"), {
      target: { value: "@alice_tg" },
    });
    fireEvent.click(within(section).getByRole("button", { name: "Save" }));
    expect(await within(section).findByText("Saved")).toBeVisible();
    const puts = fetchMock.mock.calls.filter(
      ([url, init]) => url.endsWith("/me/contact-info") && init?.method === "PUT",
    );
    const [, last] = puts[puts.length - 1]!;
    expect(JSON.parse(String(last?.body))).toEqual({
      email: "alice@example.com",
      discord: "",
      whatsapp: "",
      telegram: "@alice_tg",
      note: "",
    });
    const headers = last?.headers as Record<string, string>;
    expect(headers.Authorization).toBe("Bearer viewer-grant");
    expect(headers["X-Ether-Request"]).toBe("1");
  });
});

describe("console", () => {
  it("edits the owner's contact under Settings > General with a live preview", async () => {
    const { fake } = renderApp("/server");
    const email = await screen.findByLabelText("Email", {}, WAIT);
    const preview = screen.getByRole("heading", { name: "Preview" }).closest("section")!;
    expect(
      within(preview).getByText("Nothing is shown to viewers while every field is empty."),
    ).toBeVisible();
    fireEvent.change(email, { target: { value: "owner@example.com" } });
    fireEvent.change(screen.getByLabelText("Telegram"), { target: { value: "@owner_tg" } });
    expect(within(preview).getByRole("link", { name: "owner@example.com" })).toHaveAttribute(
      "href",
      "mailto:owner@example.com",
    );
    expect(within(preview).getByRole("link", { name: "@owner_tg" })).toHaveAttribute(
      "href",
      "https://t.me/owner_tg",
    );
    fireEvent.click(screen.getByRole("button", { name: /Save changes/ }));
    await waitFor(() => expect(calls(fake, "PUT", "/config/server")).toHaveLength(1), WAIT);
    expect(calls(fake, "PUT", "/config/server")[0]!.body).toMatchObject({
      contact: { email: "owner@example.com", telegram: "@owner_tg" },
    });
  });

  it("shows and edits a viewer's contact info on their Overview", async () => {
    const { fake } = renderApp("/viewers/2/overview");
    const heading = await screen.findByRole("heading", { name: "Contact" }, WAIT);
    const card = heading.closest("section")!;
    expect(
      await within(card).findByText(
        "No contact info yet. Viewers can add theirs on the viewer portal.",
      ),
    ).toBeVisible();
    fireEvent.click(within(card).getByRole("button", { name: "Edit" }));
    fireEvent.change(within(card).getByLabelText("Email"), {
      target: { value: "viewer@example.com" },
    });
    fireEvent.click(within(card).getByRole("button", { name: "Save" }));
    expect(await within(card).findByRole("link", { name: "viewer@example.com" })).toHaveAttribute(
      "href",
      "mailto:viewer@example.com",
    );
    expect(calls(fake, "PUT", "/viewers/2/contact-info")[0]!.body).toMatchObject({
      email: "viewer@example.com",
    });
  });
});
