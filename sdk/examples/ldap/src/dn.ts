// Distinguished names (RFC 4514), compared the way Silo's plugin does: ASCII
// letters without regard to case, every other character exactly, and the parts
// of a multi-valued RDN in any order. Unicode case folding would let
// look-alikes such as "ſilo-admins" match "silo-admins".
import { decode, encode, join } from "./ber";

interface Part {
  type: string;
  value: string;
  /** Raw "#hex" BER values stay distinct from ordinary strings. */
  hex: boolean;
}
export type DN = Part[][];

export const asciiLower = (s: string) =>
  s.replace(/[A-Z]/g, (c) => c.toLowerCase());
export const asciiEqualFold = (a: string, b: string) =>
  asciiLower(a) === asciiLower(b);

function split(raw: string, delimiters: string): string[] {
  const pieces: string[] = [];
  let start = 0;
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] === "\\") i++;
    else if (delimiters.includes(raw[i]!)) {
      pieces.push(raw.slice(start, i));
      start = i + 1;
    }
  }
  return [...pieces, raw.slice(start)];
}

function parseValue(raw: string): Omit<Part, "type"> {
  raw = raw.replace(/^ +/, "");
  while (raw.endsWith(" ")) {
    // Keep a trailing space that is escaped.
    let escapes = 0;
    for (let i = raw.length - 2; i >= 0 && raw[i] === "\\"; i--) escapes++;
    if (escapes % 2) break;
    raw = raw.slice(0, -1);
  }
  if (raw.startsWith("#")) {
    if (!/^#(?:[\da-f]{2})+$/i.test(raw)) throw new Error("bad hex value");
    return { value: raw.toLowerCase(), hex: true };
  }
  const bytes: Uint8Array[] = [];
  let start = 0;
  for (let i = 0; i < raw.length; i++) {
    if (raw[i] !== "\\") continue;
    bytes.push(encode(raw.slice(start, i)));
    const pair = raw.slice(i + 1, i + 3);
    if (/^[\da-f]{2}$/i.test(pair)) {
      bytes.push(Uint8Array.of(parseInt(pair, 16)));
      i += 2;
    } else {
      const escaped = raw[++i];
      if (!escaped || !' "#+,;<=>\\'.includes(escaped))
        throw new Error("bad escape");
      bytes.push(encode(escaped));
    }
    start = i + 1;
  }
  return {
    value: decode(join([...bytes, encode(raw.slice(start))])),
    hex: false,
  };
}

/** Parses a DN, or returns null when the text is not one. */
export function parseDN(raw: string): DN | null {
  if (!raw.trim() || raw.length > 16_384) return null;
  try {
    return split(raw, ",;").map((rdn) =>
      split(rdn, "+").map((part) => {
        const eq = part.indexOf("=");
        const type = part.slice(0, Math.max(eq, 0)).trim();
        if (!/^(?:[a-z][a-z0-9_-]*|[0-9]+(?:\.[0-9]+)+)$/i.test(type))
          throw new Error("bad attribute type");
        return { type, ...parseValue(part.slice(eq + 1)) };
      }),
    );
  } catch {
    return null;
  }
}

function escapeValue(value: string): string {
  const escaped = value
    .replace(/[\\"+,;<=>]/g, "\\$&")
    .replace(
      /[\0-\x1f]/g,
      (c) => "\\" + c.charCodeAt(0).toString(16).padStart(2, "0"),
    );
  if (escaped === " ") return "\\ ";
  return escaped.replace(/^[ #]/, "\\$&").replace(/ $/, "\\ ");
}

/** One spelling for every DN that names the same entry. */
export function canonicalDN(dn: DN): string {
  return dn
    .map((rdn) =>
      rdn
        .map(({ type, value, hex }) => {
          const lower = asciiLower(value);
          return asciiLower(type) + "=" + (hex ? lower : escapeValue(lower));
        })
        .sort()
        .join("+"),
    )
    .join(",");
}

export function sameDN(a: string, b: string): boolean {
  if (asciiEqualFold(a, b)) return true;
  const da = parseDN(a);
  const db = parseDN(b);
  return !!da && !!db && canonicalDN(da) === canonicalDN(db);
}

export function withinBase(dn: DN, base: DN): boolean {
  return (
    dn.length >= base.length &&
    canonicalDN(dn.slice(dn.length - base.length)) === canonicalDN(base)
  );
}
