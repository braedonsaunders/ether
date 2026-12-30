// RFC 4515 filters. Adapted from Ether's sdk/examples/ldap (GPL-3.0, see
// NOTICE).
import { encode, field, invalid, join, octets } from "./ber";

const attribute =
  /^(?:[a-z][a-z0-9_-]*|[0-9]+(?:\.[0-9]+)+)(?:;[a-z0-9_-]+)*$/i;
const hexByte = /^[\da-f]{2}$/i;
const bad = (): never => invalid("is not a valid LDAP filter");

export function escapeFilter(value: string | Uint8Array): string {
  return [...(typeof value === "string" ? encode(value) : value)]
    .map((byte) =>
      byte < 32 || byte >= 127 || [40, 41, 42, 92].includes(byte)
        ? "\\" + byte.toString(16).padStart(2, "0")
        : String.fromCharCode(byte),
    )
    .join("");
}

/** Decodes an assertion value and splits it at unescaped wildcards. */
function assertion(raw: string, wildcards: boolean): Uint8Array[] {
  const segments: Uint8Array[] = [];
  let bytes: Uint8Array[] = [];
  let text = "";
  const flush = () => {
    if (text) bytes.push(encode(text));
    text = "";
  };
  for (let i = 0; i < raw.length; i++) {
    const c = raw.charAt(i);
    if (c === "\\") {
      flush();
      const escaped = raw.slice(i + 1, i + 3);
      if (!hexByte.test(escaped)) bad();
      bytes.push(Uint8Array.of(parseInt(escaped, 16)));
      i += 2;
    } else if (c === "*" && wildcards) {
      flush();
      segments.push(join(bytes));
      bytes = [];
    } else {
      if ("()\0".includes(c)) bad();
      text += c;
    }
  }
  flush();
  return [...segments, join(bytes)];
}

function item(raw: string): Uint8Array {
  const match = /^([^=<>~]+?)(:=|~=|>=|<=|=)([\s\S]*)$/.exec(raw);
  if (!match) return bad();
  const name = match[1]!;
  const op = match[2]!;
  // A "*" is a wildcard only in a plain "=" test. In an extensible match such
  // as (uid:caseExactMatch:=*) it is a literal value.
  const parts = assertion(match[3]!, op === "=");
  if (op === ":=") {
    const [attr = "", ...modifiers] = name.split(":");
    const dn = modifiers[0]?.toLowerCase() === "dn";
    if (dn) modifiers.shift();
    const [rule] = modifiers;
    if (
      modifiers.length > 1 ||
      (!attr && !rule) ||
      (attr && !attribute.test(attr)) ||
      (rule !== undefined && !attribute.test(rule))
    )
      bad();
    return field(
      0xa9,
      ...(rule ? [field(0x81, encode(rule))] : []),
      ...(attr ? [field(0x82, encode(attr))] : []),
      field(0x83, parts[0]!),
      ...(dn ? [field(0x84, Uint8Array.of(255))] : []),
    );
  }
  if (!attribute.test(name)) bad();
  if (parts.length > 1) {
    if (parts.every((part) => !part.length)) return field(0x87, encode(name));
    const last = parts.length - 1;
    const components = parts.flatMap((part, i) =>
      part.length
        ? [field(i === 0 ? 0x80 : i === last ? 0x82 : 0x81, part)]
        : [],
    );
    return field(0xa4, octets(name), field(0x30, ...components));
  }
  const tag =
    op === "=" ? 0xa3 : op === ">=" ? 0xa5 : op === "<=" ? 0xa6 : 0xa8;
  return field(tag, octets(name), octets(parts[0]!));
}

export function compileFilter(filter: string): Uint8Array {
  if (filter.length > 16_384) bad();
  let offset = 0;
  function node(depth: number): Uint8Array {
    if (depth > 32 || filter[offset++] !== "(") bad();
    const op = filter[offset];
    let bytes: Uint8Array;
    if (op === "&" || op === "|" || op === "!") {
      offset++;
      const children: Uint8Array[] = [];
      while (filter[offset] === "(") children.push(node(depth + 1));
      if (!children.length || (op === "!" && children.length !== 1)) bad();
      bytes = field(op === "&" ? 0xa0 : op === "|" ? 0xa1 : 0xa2, ...children);
    } else {
      const end = filter.indexOf(")", offset);
      if (end < 0) bad();
      bytes = item(filter.slice(offset, end));
      offset = end;
    }
    if (filter[offset++] !== ")") bad();
    return bytes;
  }
  const encoded = node(0);
  if (offset !== filter.length) bad();
  return encoded;
}
