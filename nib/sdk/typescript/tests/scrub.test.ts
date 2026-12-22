import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import * as path from "node:path";
import {
  TurnForwarder,
  sanitizeUtf8,
  scrubJsonValueOnly,
  scrubSessionEvent,
  truncateUtf8,
  utf8ByteLength,
} from "../src";
import type { ForwarderFrame, SecretScrubber } from "../src";

interface CorpusVector {
  id: string;
  mode: string;
  secrets: string[];
  input: string;
  max_bytes?: number;
  max_output_bytes?: number;
  expected?: string;
  must_contain?: string[];
  must_not_contain?: string[];
  must_contain_numbers?: string[];
  decoded_must_contain?: string[];
}

interface Corpus {
  version: number;
  placeholder: string;
  vectors: CorpusVector[];
}

function loadCorpus(): Corpus {
  const corpusPath = path.resolve(
    __dirname,
    "..",
    "..",
    "..",
    "redact",
    "testdata",
    "adversarial_scrub_corpus.json",
  );
  return JSON.parse(readFileSync(corpusPath, "utf8")) as Corpus;
}

function literalScrubber(secrets: string[]): SecretScrubber {
  const ordered = Array.from(new Set(secrets))
    .filter((item) => item.length > 0)
    .sort((a, b) => b.length - a.length || a.localeCompare(b));
  return {
    scrub(text: string): string {
      let out = sanitizeUtf8(text);
      for (const secret of ordered) {
        out = out.split(secret).join("[redacted]");
      }
      return out;
    },
  };
}

function collectStrings(value: unknown, found: Set<string>): void {
  if (typeof value === "string") {
    found.add(value);
    return;
  }
  if (Array.isArray(value)) {
    for (const item of value) {
      collectStrings(item, found);
    }
    return;
  }
  if (value !== null && typeof value === "object") {
    for (const [key, item] of Object.entries(value)) {
      found.add(key);
      collectStrings(item, found);
    }
  }
}

function assertUtf8Clean(text: string): void {
  expect(sanitizeUtf8(text)).toBe(text);
  expect(Buffer.from(text, "utf8").toString("utf8")).toBe(text);
}

function assertCommon(vector: CorpusVector, out: string): void {
  assertUtf8Clean(out);
  for (const needle of vector.must_not_contain ?? []) {
    expect(out).not.toContain(needle);
  }
  for (const needle of vector.must_contain ?? []) {
    expect(out).toContain(needle);
  }
  for (const number of vector.must_contain_numbers ?? []) {
    expect(out).toContain(number);
  }
  if (vector.expected !== undefined) {
    expect(out).toBe(vector.expected);
  }
}

function mulberry32(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function randomToken(rand: () => number, length: number): string {
  const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
  let token = "sk-prop-";
  while (token.length < length) {
    token += alphabet[Math.floor(rand() * alphabet.length)];
  }
  return token;
}

function randomUtf8String(rand: () => number): string {
  const pieces = [
    "ascii",
    "é",
    "汉",
    "😀",
    "\ud800",
    "\udfff",
    "line\n",
    "tab\t",
    "\u0000",
    "\\slash\"quote",
  ];
  const count = 1 + Math.floor(rand() * 8);
  let out = "";
  for (let i = 0; i < count; i += 1) {
    out += pieces[Math.floor(rand() * pieces.length)];
  }
  return out;
}

describe("adversarial shared corpus", () => {
  const corpus = loadCorpus();

  it("loads the canonical cross-language corpus", () => {
    expect(corpus.version).toBeGreaterThanOrEqual(1);
    const modes = new Map<string, number>();
    for (const vector of corpus.vectors) {
      modes.set(vector.mode, (modes.get(vector.mode) ?? 0) + 1);
    }
    expect(modes.get("json") ?? 0).toBeGreaterThanOrEqual(8);
    expect(modes.get("text") ?? 0).toBeGreaterThanOrEqual(3);
    expect(modes.get("truncate") ?? 0).toBeGreaterThanOrEqual(4);
  });

  for (const vector of corpus.vectors) {
    it(`${vector.id} (${vector.mode})`, () => {
      const scrubber = literalScrubber(vector.secrets);
      if (vector.mode === "json") {
        const out = scrubJsonValueOnly(scrubber, vector.input);
        assertCommon(vector, out);
        const decoded = JSON.parse(out) as unknown;
        const found = new Set<string>();
        collectStrings(decoded, found);
        for (const expected of vector.decoded_must_contain ?? []) {
          expect(found.has(expected)).toBe(true);
        }
        return;
      }
      if (vector.mode === "text") {
        assertCommon(vector, scrubber.scrub(vector.input));
        return;
      }
      if (vector.mode === "truncate") {
        const scrubbed = scrubber.scrub(vector.input);
        const maxBytes = vector.max_bytes ?? 0;
        const out = truncateUtf8(scrubbed, maxBytes);
        assertCommon(vector, out);
        if (maxBytes > 0) {
          expect(utf8ByteLength(out)).toBeLessThanOrEqual(maxBytes);
        } else {
          expect(out).toBe("");
        }
        return;
      }
      throw new Error(`unknown corpus mode: ${vector.mode}`);
    });
  }
});

describe("scrubJsonValueOnly", () => {
  it("preserves token-level numbers, duplicate keys, and whitespace", () => {
    const scrubber = literalScrubber(["sk-secret-123456"]);
    const raw =
      '{ "dup": "sk-secret-123456", "dup": "ok", "big": 9007199254740993, "precise": 1.2345678901234567890123456789, "tiny": 1e-308 }';
    const out = scrubJsonValueOnly(scrubber, raw);
    expect(out).toContain("9007199254740993");
    expect(out).toContain("1.2345678901234567890123456789");
    expect(out).toContain("1e-308");
    expect(out).toContain('"dup": "ok"');
    expect(out).not.toContain("sk-secret-123456");
    expect(JSON.parse(out)).toBeTruthy();
  });

  it("falls back to plain scrubbing for invalid JSON and normalizes lone surrogates", () => {
    const scrubber = literalScrubber(["sk-secret-123456"]);
    const out = scrubJsonValueOnly(scrubber, "not-json \ud800 sk-secret-123456");
    expect(out).not.toContain("sk-secret-123456");
    assertUtf8Clean(out);
  });

  it("never breaks valid JSON when scrubbed text contains quotes or newlines", () => {
    const secret = 'quote"slash\\newline\nsecret';
    const scrubber = literalScrubber([secret]);
    const input = JSON.stringify({ key: `before ${secret} after`, n: 42 });
    const out = scrubJsonValueOnly(scrubber, input);
    const decoded = JSON.parse(out) as { key: string; n: number };
    expect(decoded.key).toBe("before [redacted] after");
    expect(decoded.n).toBe(42);
  });
});

describe("scrubSessionEvent and TurnForwarder egress", () => {
  it("scrubs text before truncating and preserves streaming delta text", () => {
    const scrubber = literalScrubber(["sk-session-secret-abcdef"]);
    const maxFieldBytes = 34;
    const scrubbedFull = "prefix 汉汉 [redacted] suffix tail";
    const complete = scrubSessionEvent(
      scrubber,
      {
        kind: 2,
        text: `prefix 汉汉 sk-session-secret-abcdef suffix tail`,
        errorMessage: "error sk-session-secret-abcdef",
        argumentsJson: '{"n":9007199254740993,"secret":"sk-session-secret-abcdef"}',
      },
      maxFieldBytes,
    );
    expect(complete.text).toContain("[redacted]");
    expect(complete.text).not.toBe(scrubbedFull);
    expect(complete.text).toMatch(/\.\.\.$/);
    expect(complete.errorMessage).not.toContain("sk-session-secret-abcdef");
    expect(utf8ByteLength(complete.text as string)).toBeLessThanOrEqual(maxFieldBytes);
    expect(complete.argumentsJson).toContain("9007199254740993");
    expect(complete.argumentsJson).not.toContain("sk-session-secret-abcdef");
    expect(() => JSON.parse(complete.argumentsJson as string)).not.toThrow();

    const streamingText = `delta 汉 sk-session-secret-abcdef`;
    const streaming = scrubSessionEvent(
      scrubber,
      { kind: 1, text: streamingText },
      maxFieldBytes,
    );
    expect(streaming.text).toBe("delta 汉 [redacted]");
  });

  it("scrubs every event emitted through TurnForwarder.write path", async () => {
    const frames: ForwarderFrame[] = [];
    const forwarder = new TurnForwarder({
      writer: (frame) => {
        frames.push(frame);
      },
      scrubber: literalScrubber(["sk-wire-secret-999999"]),
      maxFieldBytes: 48,
    });
    try {
      await forwarder.emitEvent({
        kind: 2,
        text: `wire 汉汉 sk-wire-secret-999999 trailing`,
        error_message: "boom sk-wire-secret-999999",
        arguments_json: '{"v":1.0000000000000000000000000001,"s":"sk-wire-secret-999999"}',
      });
      forwarder.setEventScrubber(literalScrubber(["sk-rotated-secret-42"]), 64);
      await forwarder.emitEvent({
        kind: 2,
        text: "rotated sk-rotated-secret-42",
      });
      await forwarder.drain();
    } finally {
      await forwarder.close();
    }
    expect(frames).toHaveLength(2);
    const first = frames[0].event as Record<string, unknown>;
    expect(String(first.text)).not.toContain("sk-wire-secret-999999");
    expect(String(first.text)).toContain("[redacted]");
    expect(utf8ByteLength(String(first.text))).toBeLessThanOrEqual(48);
    expect(String(first.error_message)).not.toContain("sk-wire-secret-999999");
    expect(String(first.arguments_json)).toContain("1.0000000000000000000000000001");
    expect(String(first.arguments_json)).not.toContain("sk-wire-secret-999999");
    expect(() => JSON.parse(String(first.arguments_json))).not.toThrow();
    const second = frames[1].event as Record<string, unknown>;
    expect(String(second.text)).toBe("rotated [redacted]");
    expect(() => JSON.parse(JSON.stringify(frames))).not.toThrow();
  });
});

describe("deterministic property tests", () => {
  it("valid JSON stays valid and keeps non-secret tokens across 250 seeded cases", () => {
    for (let iteration = 0; iteration < 250; iteration += 1) {
      const rand = mulberry32(14800 + iteration);
      const secrets = [randomToken(rand, 18), randomToken(rand, 24)];
      const scrubber = literalScrubber(secrets);
      const inject = iteration % 3 === 0;
      const text = `${randomUtf8String(rand)}${inject ? secrets[0] : ""}${randomUtf8String(rand)}`;
      const decimal = `${iteration}.${String(iteration).repeat(7)}1234567890123456789`;
      const bigInt = String(9007199254740993n + BigInt(iteration) * 97n);
      const raw = `{"s":${JSON.stringify(text)},"arr":[{"k":${JSON.stringify(text)}},${bigInt},${decimal},true,false,null]}`;
      const out = scrubJsonValueOnly(scrubber, raw);
      assertUtf8Clean(out);
      expect(() => JSON.parse(out)).not.toThrow();
      expect(out).toContain(bigInt);
      expect(out).toContain(decimal);
      for (const secret of secrets) {
        expect(out).not.toContain(secret);
      }
      expect(out).toContain("true");
      expect(out).toContain("false");
      expect(out).toContain("null");
    }
  });

  it("scrub-before-truncate never splits UTF-8 or leaks secrets across 250 seeded cases", () => {
    for (let iteration = 0; iteration < 250; iteration += 1) {
      const rand = mulberry32(14900 + iteration);
      const secret = randomToken(rand, 20);
      const scrubber = literalScrubber([secret]);
      const text = `${randomUtf8String(rand)} ${secret} ${randomUtf8String(rand)}`;
      const maxBytes = Math.floor(rand() * 64) - 2;
      const scrubbed = scrubber.scrub(text);
      const out = truncateUtf8(scrubbed, maxBytes);
      assertUtf8Clean(out);
      if (maxBytes <= 0) {
        expect(out).toBe("");
      } else {
        expect(utf8ByteLength(out)).toBeLessThanOrEqual(maxBytes);
      }
      if (maxBytes >= 8) {
        expect(out).not.toContain("sk-prop-");
      }
      const scrubbedText = scrubJsonValueOnly(scrubber, JSON.stringify(rawJsonValue(text, secret)));
      assertUtf8Clean(scrubbedText);
      expect(scrubbedText).not.toContain(secret);
      expect(() => JSON.parse(scrubbedText)).not.toThrow();
    }
  });

  it("randomized SessionEvents always yield valid UTF-8 and valid JSON payloads", () => {
    for (let iteration = 0; iteration < 150; iteration += 1) {
      const rand = mulberry32(15000 + iteration);
      const secret = randomToken(rand, 22);
      const scrubber = literalScrubber([secret]);
      const text = `${randomUtf8String(rand)} ${secret}`;
      const args = JSON.stringify({
        token: secret,
        nested: [text, 9007199254740993],
      });
      const maxBytes = Math.floor(rand() * 80);
      const kind = [1, 3, 6, 9, 2, 7][Math.floor(rand() * 6)];
      const event = scrubSessionEvent(
        scrubber,
        {
          kind,
          text,
          errorMessage: text,
          argumentsJson: args,
          resultJson: args,
          rawSdkEventJson: args,
        },
        maxBytes,
      );
      for (const value of Object.values(event)) {
        if (typeof value === "string") {
          assertUtf8Clean(value);
          expect(value).not.toContain(secret);
        }
      }
      expect(() => JSON.parse(event.argumentsJson as string)).not.toThrow();
      expect(() => JSON.parse(event.resultJson as string)).not.toThrow();
      expect(() => JSON.parse(event.rawSdkEventJson as string)).not.toThrow();
      const streamKind = kind === 1 || kind === 3 || kind === 6 || kind === 9;
      if (streamKind) {
        expect(event.text).toBe(scrubber.scrub(text));
      } else if (maxBytes > 0) {
        expect(utf8ByteLength(event.text as string)).toBeLessThanOrEqual(maxBytes);
      }
    }
  });
});

function rawJsonValue(text: string, secret: string): Record<string, unknown> {
  return {
    kind: "adversarial",
    text,
    secret,
    numbers: [9007199254740993, secret.length],
  };
}
