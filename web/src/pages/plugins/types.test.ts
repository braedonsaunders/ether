import { describe, expect, it } from "vitest";
import { buildGrantItems, schemaToFieldGroups, type PluginDetail } from "./types";

describe("plugin settings fields", () => {
  it.each([
    { fields: [{ key: "credential", type: "secret" }] },
    { properties: { credential: { kind: "secret" } } },
  ])("renders a schema-defined credential as a secret field", (schema) => {
    const groups = schemaToFieldGroups(schema, {}, {}, null);
    expect(groups[0]?.fields[0]).toMatchObject({ key: "credential", kind: "secret" });
  });

  it("shows a disabled bool locked at its default", () => {
    const schema = {
      fields: [
        { key: "always", kind: "bool", disabled: true, default: true },
        { key: "free", kind: "bool", default: true },
      ],
    };
    const fields = schemaToFieldGroups(schema, { always: false }, {}, null)[0]?.fields;
    expect(fields?.[0]).toMatchObject({
      key: "always",
      kind: "bool",
      disabled: true,
      disabledValue: true,
    });
    expect(fields?.[1]).not.toHaveProperty("disabled");
  });
});

describe("plugin permission rows", () => {
  const rows = (identity: string, events: { subscribe?: string[]; publish?: unknown[] }) =>
    buildGrantItems({
      permissions: { declared: { viewers: { identity } }, lines: [] },
      capabilities: ["events"],
      manifest: { ether: { contributes: { events } } },
    } as unknown as PluginDetail).map((item) => item.label);

  it("says who is seen and which way events go", () => {
    expect(rows("all", { publish: [{}] })).toEqual([
      "Sees who is watching (every viewer)",
      "Publishes custom events to Flows",
    ]);
    expect(rows("granted_viewers", { subscribe: ["a"], publish: [{}] })).toEqual([
      "Sees who is watching (viewers you choose)",
      "Gets play and new-release events",
    ]);
  });
});
