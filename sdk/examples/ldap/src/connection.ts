import {
  decode,
  decodeLoose,
  encode,
  field,
  integer,
  invalid,
  join,
  lengthValue,
  lengthWidth,
  number,
  octets,
  Reader,
  sequence,
} from "./ber";
import { compileFilter } from "./filter";
import { dialTCP, type HostedConn } from "./tcp";

const chunkSize = 32 * 1024;

export const code = {
  sizeLimitExceeded: 4,
  strongAuthRequired: 8,
  confidentialityRequired: 13,
  constraintViolation: 19,
  noSuchObject: 32,
  invalidDNSyntax: 34,
  invalidCredentials: 49,
  unwillingToPerform: 53,
} as const;

const meaning: Record<number, string> = {
  8: "it requires an encrypted connection",
  11: "a search limit was exceeded",
  13: "it requires an encrypted connection",
  32: "no such entry",
  34: "not a valid directory name (DN)",
  49: "wrong name or password",
  50: "not permitted",
};

/** An answer from a working directory that refuses the request. */
export class LDAPError extends Error {
  constructor(
    readonly code: number,
    readonly diagnostic: string,
    readonly controls: Control[] = [],
  ) {
    super(
      (meaning[code] ?? "the directory answered with LDAP result " + code) +
        (diagnostic ? " (" + diagnostic + ")" : ""),
    );
  }
}

export interface Control {
  oid: string;
  value: Uint8Array;
}

export class Entry {
  private readonly attributes = new Map<string, Uint8Array[]>();
  constructor(readonly dn: string) {}

  add(name: string, values: Uint8Array[]) {
    const key = name.toLowerCase();
    this.attributes.set(key, [...(this.attributes.get(key) ?? []), ...values]);
  }
  raw(name: string): Uint8Array[] {
    return this.attributes.get(name.toLowerCase()) ?? [];
  }
  values(name: string): string[] {
    return this.raw(name).map(decodeLoose);
  }
  value(name: string): string {
    return this.values(name)[0] ?? "";
  }
  names(): string[] {
    return [...this.attributes.keys()];
  }
}

export interface SearchRequest {
  base: string;
  /** The whole subtree, or the base entry alone. */
  scope?: "sub" | "base";
  filter: string;
  attributes: string[];
  /** Stop after this many entries. 0 asks for all of them. */
  limit?: number;
}
export interface SearchResult {
  entries: Entry[];
  referrals: string[];
}

/** What the sign-in logic needs from a directory connection. */
export interface Directory {
  /** Resolves with the response controls, or throws an LDAPError. */
  bind(dn: string, password: string): Control[];
  search(request: SearchRequest): SearchResult;
  close(): void;
}

export interface Server {
  tls: boolean;
  /** host:port, with IPv6 hosts in brackets. */
  address: string;
}
export interface ConnectOptions {
  startTLS: boolean;
  requestTimeoutMs: number;
  /** Ask Active Directory not to refer searches to other domains. */
  domainScope: boolean;
}

const passwordPolicy = "1.3.6.1.4.1.42.2.27.8.5.1";
const domainScope = "1.2.840.113556.1.4.1339";
const startTLSOperation = "1.3.6.1.4.1.1466.20037";

function parseControls(data: Uint8Array): Control[] {
  const controls: Control[] = [];
  const list = new Reader(data);
  while (!list.done) {
    const control = list.child(0x30);
    const oid = decodeLoose(control.next(4).data);
    let value: Uint8Array = new Uint8Array();
    while (!control.done) {
      const part = control.next();
      if (part.tag === 4) value = part.data;
    }
    controls.push({ oid, value });
  }
  return controls;
}

function parseEntry(data: Uint8Array): Entry {
  const body = new Reader(data);
  const entry = new Entry(decode(body.next(4).data));
  const list = body.child(0x30);
  while (!list.done) {
    const attribute = list.child(0x30);
    const name = decode(attribute.next(4).data);
    const set = attribute.child(0x31);
    const values: Uint8Array[] = [];
    while (!set.done) values.push(set.next(4).data);
    entry.add(name, values);
  }
  return entry;
}

interface Answer {
  tag: number;
  data: Uint8Array;
  controls: Control[];
}

export class Connection implements Directory {
  private id = 0;
  private buffer: Uint8Array = new Uint8Array();

  constructor(
    private readonly conn: HostedConn,
    private readonly options: ConnectOptions,
  ) {}

  close() {
    try {
      this.conn.close();
    } catch {
      // The host closes the socket when the request ends.
    }
  }

  private take(size: number): Uint8Array {
    const parts = [this.buffer];
    let have = this.buffer.length;
    while (have < size) {
      const chunk = this.conn.read(chunkSize);
      if (!chunk.length) invalid("the directory closed the connection");
      parts.push(chunk);
      have += chunk.length;
    }
    const bytes = join(parts);
    this.buffer = bytes.subarray(size);
    return bytes.subarray(0, size);
  }

  private send(operation: Uint8Array, ...controls: string[]) {
    this.id++;
    const packet = sequence(
      integer(this.id),
      operation,
      ...(controls.length
        ? [field(0xa0, ...controls.map((oid) => sequence(octets(oid))))]
        : []),
    );
    for (let i = 0; i < packet.length; i += chunkSize)
      this.conn.write(packet.subarray(i, i + chunkSize));
  }

  private receive(): Answer {
    const head = this.take(2);
    const first = head[1]!;
    if (head[0] !== 0x30) invalid("the server does not speak LDAP");
    const size = lengthValue(first, this.take(lengthWidth(first)));
    const message = new Reader(this.take(size));
    const id = number(message.next(2).data);
    const { tag, data } = message.next();
    if (id === 0) invalid("the directory ended the connection");
    if (id !== this.id) invalid();
    const controls = message.done ? [] : parseControls(message.next(0xa0).data);
    return { tag, data, controls };
  }

  /** Reads an LDAPResult. Any result code but success throws. */
  private finish({ data, controls }: Answer) {
    const result = new Reader(data);
    const resultCode = number(result.next(0x0a).data);
    result.next(4);
    const diagnostic = decodeLoose(result.next(4).data)
      .replace(/[\0-\x1f\x7f]+/g, " ")
      .trim()
      .slice(0, 300);
    if (resultCode !== 0) throw new LDAPError(resultCode, diagnostic, controls);
  }

  startTLS() {
    this.send(field(0x77, field(0x80, encode(startTLSOperation))));
    const answer = this.receive();
    if (answer.tag !== 0x78) invalid();
    this.finish(answer);
    // Data sent before the handshake is not protected, so it can't be trusted.
    if (this.buffer.length) invalid();
    this.conn.startTLS();
  }

  bind(dn: string, password: string): Control[] {
    // An empty password is an unauthenticated bind (RFC 4513 5.1.2), which
    // many servers answer with success.
    if (!password) invalid("empty password");
    this.send(
      field(0x60, integer(3), octets(dn), field(0x80, encode(password))),
      passwordPolicy,
    );
    const answer = this.receive();
    if (answer.tag !== 0x61) invalid();
    this.finish(answer);
    return answer.controls;
  }

  search(request: SearchRequest): SearchResult {
    const { base, scope = "sub", filter, attributes, limit = 0 } = request;
    this.send(
      field(
        0x63,
        octets(base),
        integer(scope === "sub" ? 2 : 0, 0x0a),
        integer(0, 0x0a),
        integer(limit),
        integer(Math.ceil(this.options.requestTimeoutMs / 1000)),
        field(1, Uint8Array.of(0)),
        compileFilter(filter),
        sequence(...attributes.map((name) => octets(name))),
      ),
      ...(this.options.domainScope ? [domainScope] : []),
    );
    const entries: Entry[] = [];
    const referrals: string[] = [];
    for (;;) {
      const answer = this.receive();
      if (answer.tag === 0x64) entries.push(parseEntry(answer.data));
      else if (answer.tag === 0x73) {
        const urls = new Reader(answer.data);
        while (!urls.done) referrals.push(decodeLoose(urls.next(4).data));
      } else if (answer.tag === 0x65) {
        try {
          this.finish(answer);
        } catch (error) {
          // A size limit the caller asked for is expected once it has its
          // entries. Any other truncation is the server's own limit, and a
          // partial list (of groups, say) must not pass as the whole answer.
          if (
            !(error instanceof LDAPError) ||
            error.code !== code.sizeLimitExceeded ||
            limit <= 0 ||
            entries.length < limit
          )
            throw error;
        }
        return { entries, referrals };
      } else if (answer.tag !== 0x79) invalid();
    }
  }
}

/** Connects to one server and encrypts the connection as configured. */
export function open(server: Server, options: ConnectOptions): Directory {
  let conn: HostedConn;
  try {
    conn = dialTCP(server.address, server.tls);
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    if (/permission|denied/i.test(message))
      throw new Error(
        "Ether does not allow this address yet; add " +
          server.address +
          " under Approved addresses" +
          " (and the server's IP address with the same port if the name points to a private or loopback address)",
      );
    throw new Error(
      server.tls
        ? "could not connect, or the certificate is not trusted"
        : "could not connect",
    );
  }
  const directory = new Connection(conn, options);
  try {
    conn.deadlines(options.requestTimeoutMs, options.requestTimeoutMs);
    if (options.startTLS && !server.tls) {
      try {
        directory.startTLS();
      } catch (error) {
        throw new Error(
          "StartTLS failed: " +
            (error instanceof LDAPError
              ? error.message
              : "no answer, or the certificate is not trusted"),
        );
      }
    }
    return directory;
  } catch (error) {
    directory.close();
    throw error;
  }
}
