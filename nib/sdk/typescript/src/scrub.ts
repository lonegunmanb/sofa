/**
 * Single choke-point scrubbing for outbound v2 SessionEvents.
 *
 * This module is intentionally dependency-free (no imports) so the exact same
 * source can be executed by Node's built-in test runner as well as the compiled
 * CommonJS package.
 */

export interface SecretScrubber {
  scrub(text: string): string;
}

export interface SessionEventRecord {
  kind?: unknown;
  text?: unknown;
  errorMessage?: unknown;
  argumentsJson?: unknown;
  resultJson?: unknown;
  rawSdkEventJson?: unknown;
  [key: string]: unknown;
}

const TRUNCATION_SUFFIX = "...";
const STREAMING_DELTA_KINDS = new Set<number>([1, 3, 6, 9]);
const PLAIN_TEXT_FIELDS = ["text", "errorMessage", "error_message"] as const;
const JSON_PAYLOAD_FIELDS = [
  "argumentsJson",
  "resultJson",
  "rawSdkEventJson",
  "arguments_json",
  "result_json",
  "raw_sdk_event_json",
] as const;

/** Replace lone UTF-16 surrogates so the string is always UTF-8 encodable. */
export function sanitizeUtf8(text: string): string {
  let out = "";
  for (let i = 0; i < text.length; i += 1) {
    const code = text.charCodeAt(i);
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = i + 1 < text.length ? text.charCodeAt(i + 1) : 0;
      if (next >= 0xdc00 && next <= 0xdfff) {
        out += text[i] + text[i + 1];
        i += 1;
      } else {
        out += "\ufffd";
      }
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      out += "\ufffd";
    } else {
      out += text[i];
    }
  }
  return out;
}

function codePointUtf8Length(codePoint: number): number {
  if (codePoint <= 0x7f) {
    return 1;
  }
  if (codePoint <= 0x7ff) {
    return 2;
  }
  if (codePoint <= 0xffff) {
    return 3;
  }
  return 4;
}

/** UTF-8 byte length of a string after lone-surrogate sanitization. */
export function utf8ByteLength(text: string): number {
  let total = 0;
  for (const char of sanitizeUtf8(text)) {
    total += codePointUtf8Length(char.codePointAt(0) as number);
  }
  return total;
}

function takeUtf8Prefix(text: string, budget: number): string {
  let used = 0;
  let out = "";
  for (const char of text) {
    const bytes = codePointUtf8Length(char.codePointAt(0) as number);
    if (used + bytes > budget) {
      break;
    }
    used += bytes;
    out += char;
  }
  return out;
}

/**
 * UTF-8-safe truncation bounded by maxBytes including any ellipsis. Never
 * splits a multi-byte code point; a non-positive maxBytes yields "".
 */
export function truncateUtf8(text: string, maxBytes: number): string {
  if (maxBytes <= 0) {
    return "";
  }
  const clean = sanitizeUtf8(text);
  if (utf8ByteLength(clean) <= maxBytes) {
    return clean;
  }
  if (maxBytes <= TRUNCATION_SUFFIX.length) {
    return takeUtf8Prefix(clean, maxBytes);
  }
  return (
    takeUtf8Prefix(clean, maxBytes - TRUNCATION_SUFFIX.length) +
    TRUNCATION_SUFFIX
  );
}

function utf8Encode(text: string): Uint8Array {
  const bytes: number[] = [];
  for (const char of sanitizeUtf8(text)) {
    const codePoint = char.codePointAt(0) as number;
    if (codePoint <= 0x7f) {
      bytes.push(codePoint);
    } else if (codePoint <= 0x7ff) {
      bytes.push(0xc0 | (codePoint >> 6), 0x80 | (codePoint & 0x3f));
    } else if (codePoint <= 0xffff) {
      bytes.push(
        0xe0 | (codePoint >> 12),
        0x80 | ((codePoint >> 6) & 0x3f),
        0x80 | (codePoint & 0x3f),
      );
    } else {
      bytes.push(
        0xf0 | (codePoint >> 18),
        0x80 | ((codePoint >> 12) & 0x3f),
        0x80 | ((codePoint >> 6) & 0x3f),
        0x80 | (codePoint & 0x3f),
      );
    }
  }
  return Uint8Array.from(bytes);
}

function utf8Decode(bytes: Uint8Array): string {
  let out = "";
  let i = 0;
  while (i < bytes.length) {
    const first = bytes[i];
    if (first < 0x80) {
      out += String.fromCharCode(first);
      i += 1;
      continue;
    }
    let extra = 0;
    if ((first & 0xe0) === 0xc0) {
      extra = 1;
    } else if ((first & 0xf0) === 0xe0) {
      extra = 2;
    } else if ((first & 0xf8) === 0xf0) {
      extra = 3;
    }
    if (extra === 0 || i + extra >= bytes.length) {
      out += "\ufffd";
      i += 1;
      continue;
    }
    let value = first & (0xff >> (extra + 2));
    let valid = true;
    for (let k = 1; k <= extra; k += 1) {
      const next = bytes[i + k];
      if ((next & 0xc0) !== 0x80) {
        valid = false;
        break;
      }
      value = (value << 6) | (next & 0x3f);
    }
    const minimum = extra === 1 ? 0x80 : extra === 2 ? 0x800 : 0x10000;
    if (
      !valid ||
      value < minimum ||
      value > 0x10ffff ||
      (value >= 0xd800 && value <= 0xdfff)
    ) {
      out += "\ufffd";
      i += 1;
      continue;
    }
    out += String.fromCodePoint(value);
    i += extra + 1;
  }
  return out;
}

/**
 * Scrub every JSON string key and value while keeping valid JSON valid. A
 * token-level scan copies non-string tokens (high-precision numbers, duplicate
 * keys, punctuation, whitespace) verbatim instead of round-tripping through
 * JSON.parse's lossy number representation. Empty or non-JSON input falls back
 * to plain scrubbing.
 */
export function scrubJsonValueOnly(
  scrubber: SecretScrubber | null | undefined,
  raw: string,
): string {
  const cleanRaw = sanitizeUtf8(raw);
  if (!scrubber) {
    return cleanRaw;
  }
  try {
    JSON.parse(cleanRaw);
  } catch {
    return sanitizeUtf8(scrubber.scrub(cleanRaw));
  }
  let out = "";
  let i = 0;
  while (i < cleanRaw.length) {
    const char = cleanRaw[i];
    if (char !== '"') {
      out += char;
      i += 1;
      continue;
    }
    const start = i;
    i += 1;
    while (i < cleanRaw.length) {
      const current = cleanRaw[i];
      if (current === "\\") {
        i += 2;
        continue;
      }
      if (current === '"') {
        i += 1;
        break;
      }
      i += 1;
    }
    const literal = cleanRaw.slice(start, i);
    const decoded = JSON.parse(literal) as string;
    const scrubbed = sanitizeUtf8(scrubber.scrub(sanitizeUtf8(decoded)));
    out += JSON.stringify(scrubbed);
  }
  return out;
}

function isStreamingKind(kind: unknown): boolean {
  return typeof kind === "number" && STREAMING_DELTA_KINDS.has(kind);
}

function isNonEmptyValue(value: unknown): boolean {
  if (value === undefined || value === null) {
    return false;
  }
  if (typeof value === "string") {
    return value.length > 0;
  }
  if (value instanceof Uint8Array) {
    return value.byteLength > 0;
  }
  return true;
}

function scrubPlainField(
  scrubber: SecretScrubber,
  value: string,
  kind: unknown,
  field: string,
  maxFieldBytes: number,
): string {
  let scrubbed = sanitizeUtf8(scrubber.scrub(value));
  if (maxFieldBytes > 0 && !(field === "text" && isStreamingKind(kind))) {
    scrubbed = truncateUtf8(scrubbed, maxFieldBytes);
  }
  return scrubbed;
}

function scrubJsonField(scrubber: SecretScrubber, value: unknown): unknown {
  const wasString = typeof value === "string";
  let raw: string;
  if (wasString) {
    raw = value as string;
  } else if (value instanceof Uint8Array) {
    raw = utf8Decode(value);
  } else {
    return value;
  }
  if (!raw) {
    return value;
  }
  const scrubbed = scrubJsonValueOnly(scrubber, raw);
  if (wasString) {
    return scrubbed;
  }
  const bytes = utf8Encode(scrubbed);
  if (typeof Buffer !== "undefined" && Buffer.isBuffer(value)) {
    return Buffer.from(bytes);
  }
  return bytes;
}

/**
 * Scrub every secret-bearing field of event in place. Plain text is scrubbed
 * in full before truncation; JSON payloads use value-only scrubbing so valid
 * JSON stays valid. A non-positive maxFieldBytes disables truncation, and
 * streaming delta kinds keep their text intact.
 */
export function scrubSessionEvent<T extends SessionEventRecord>(
  scrubber: SecretScrubber | null | undefined,
  event: T,
  maxFieldBytes = 0,
): T {
  if (!scrubber || event === null || event === undefined) {
    return event;
  }
  for (const field of PLAIN_TEXT_FIELDS) {
    const value = event[field];
    if (typeof value !== "string" || !isNonEmptyValue(value)) {
      continue;
    }
    event[field] = scrubPlainField(
      scrubber,
      value,
      event.kind,
      field,
      maxFieldBytes,
    );
  }
  for (const field of JSON_PAYLOAD_FIELDS) {
    const value = event[field];
    if (!isNonEmptyValue(value)) {
      continue;
    }
    event[field] = scrubJsonField(scrubber, value);
  }
  return event;
}
