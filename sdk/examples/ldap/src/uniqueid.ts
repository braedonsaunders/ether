// Unique IDs, ported from silo-plugin-auth-ldap. Active Directory stores
// GUIDs with the first three fields little-endian.
import type { Entry } from "./connection";
import { escapeFilter } from "./filter";

const binaryIDs = new Set([
  "objectguid",
  "ms-ds-consistencyguid",
  "msds-consistencyguid",
]);
const byteOrder = [3, 2, 1, 0, 5, 4, 7, 6, 8, 9, 10, 11, 12, 13, 14, 15];

const isBinary = (attribute: string) => binaryIDs.has(attribute.toLowerCase());

/** The account's ID as Ether stores it, or "" when the entry has none. */
export function uniqueID(entry: Entry, attribute: string): string {
  if (!isBinary(attribute)) {
    const id = entry.value(attribute);
    // Version 1 stored these in lower case, and linked viewers depend on it.
    return attribute.toLowerCase() === "entryuuid" ? id.toLowerCase() : id;
  }
  const raw = entry.raw(attribute)[0];
  if (raw?.length !== 16) return "";
  const hex = byteOrder
    .map((i) => raw[i]!.toString(16).padStart(2, "0"))
    .join("");
  return hex.replace(/^(.{8})(.{4})(.{4})(.{4})(.{12})$/, "$1-$2-$3-$4-$5");
}

/** The escaped filter value for an ID, or null when it can't be one. */
export function uniqueIDAssertion(
  attribute: string,
  id: string,
): string | null {
  if (!isBinary(attribute)) return escapeFilter(id);
  const hex = id.replace(/[{}-]/g, "");
  if (!/^[\da-f]{32}$/i.test(hex)) return null;
  return byteOrder
    .map((i) => "\\" + hex.slice(i * 2, i * 2 + 2).toLowerCase())
    .join("");
}
