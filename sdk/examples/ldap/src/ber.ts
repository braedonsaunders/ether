// LDAP uses definite-length BER. Adapted from Ether's sdk/examples/ldap
// (GPL-3.0, see NOTICE).
export const encode = (text: string) => new TextEncoder().encode(text);
export const decode = (bytes: Uint8Array) =>
  new TextDecoder("utf-8", { fatal: true }).decode(bytes);
/** For server messages, where a bad byte must not hide the message. */
export const decodeLoose = (bytes: Uint8Array) =>
  new TextDecoder("utf-8").decode(bytes);

export function invalid(what = "the directory sent an invalid answer"): never {
  throw new Error(what);
}

export function join(parts: Uint8Array[]): Uint8Array {
  const bytes = new Uint8Array(parts.reduce((n, part) => n + part.length, 0));
  let offset = 0;
  for (const part of parts) {
    bytes.set(part, offset);
    offset += part.length;
  }
  return bytes;
}

function unsigned(n: number): Uint8Array {
  const bytes = [n % 256];
  for (n = Math.floor(n / 256); n > 0; n = Math.floor(n / 256))
    bytes.unshift(n % 256);
  return Uint8Array.from(bytes);
}

export function field(tag: number, ...parts: Uint8Array[]): Uint8Array {
  const size = parts.reduce((n, part) => n + part.length, 0);
  const length = unsigned(size);
  const header =
    size < 128 ? [tag, size] : [tag, 128 + length.length, ...length];
  return join([Uint8Array.from(header), ...parts]);
}

export function integer(value: number, tag = 2): Uint8Array {
  const bytes = unsigned(value);
  return field(
    tag,
    ...(bytes[0]! >= 128 ? [Uint8Array.of(0), bytes] : [bytes]),
  );
}

export const sequence = (...parts: Uint8Array[]) => field(0x30, ...parts);
export const octets = (value: string | Uint8Array) =>
  field(4, typeof value === "string" ? encode(value) : value);

export function number(bytes: Uint8Array): number {
  if (!bytes.length || bytes.length > 5 || bytes[0]! >= 128) invalid();
  return bytes.reduce((n, byte) => n * 256 + byte, 0);
}

export const maxMessage = 1024 * 1024;

/** How many length bytes follow the first one. */
export function lengthWidth(first: number): number {
  if (first < 128) return 0;
  if (first < 129 || first > 132) invalid();
  return first - 128;
}

export function lengthValue(first: number, trailing: Uint8Array): number {
  const length =
    first < 128 ? first : trailing.reduce((n, byte) => n * 256 + byte, 0);
  if (length > maxMessage) invalid("the directory sent too much data");
  return length;
}

export class Reader {
  private offset = 0;
  constructor(private readonly bytes: Uint8Array) {}

  get done(): boolean {
    return this.offset === this.bytes.length;
  }
  private take(size: number): Uint8Array {
    if (this.offset + size > this.bytes.length) invalid();
    const part = this.bytes.subarray(this.offset, this.offset + size);
    this.offset += size;
    return part;
  }
  next(expected?: number): { tag: number; data: Uint8Array } {
    const head = this.take(2);
    const tag = head[0]!;
    const first = head[1]!;
    if (expected !== undefined && tag !== expected) invalid();
    const length = lengthValue(first, this.take(lengthWidth(first)));
    return { tag, data: this.take(length) };
  }
  child(tag: number): Reader {
    return new Reader(this.next(tag).data);
  }
}
