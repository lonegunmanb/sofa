import { afterEach, describe, expect, it } from "vitest";
import { spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import * as grpc from "@grpc/grpc-js";
import {
  buildClientCredentials,
  chatSseDone,
  chatSseEvent,
  chatToolCallSse,
  checkHealth,
  existsNoEqualSign,
  generateClientCertificate,
  grpcClientOptions,
  loadHarnessPackage,
  loadHealthPackage,
  packageRoot,
  repoProtoDir,
  reserveFreePort,
  responsesSseEvent,
  serverCertPemFromBase64,
  shutdownPlugin,
  startSseServer,
  waitForExit,
  type SseServerHandle,
} from "./helpers";
import { selectServeTransport } from "../src";

const children: ChildProcess[] = [];
const sseServers: SseServerHandle[] = [];

afterEach(async () => {
  for (const child of children.splice(0)) {
    if (child.exitCode === null) {
      child.kill("SIGKILL");
    }
  }
  for (const server of sseServers.splice(0)) {
    await server.close();
  }
});

interface StartedPlugin {
  child: ChildProcess;
  handshakeLine: string;
  handshakeFields: string[];
  socketPath: string;
  target: string;
  credentials: ReturnType<typeof buildClientCredentials>;
  tmpDir: string;
  stderr: () => string;
  stdout: () => string;
}

function parseHandshake(line: string): string[] {
  const fields = line.split("|");
  expect(fields).toHaveLength(6);
  expect(fields[0]).toBe("1");
  expect(fields[1]).toBe("2");
  expect(fields[4]).toBe("grpc");
  expect(existsNoEqualSign(fields[5])).toBe(true);
  expect(() => serverCertPemFromBase64(fields[5])).not.toThrow();
  expect(fields[5].startsWith("MII")).toBe(true);
  return fields;
}

async function startPlugin(
  command: string,
  args: string[],
  envOverrides: Record<string, string> = {},
  useTcp = false,
): Promise<StartedPlugin> {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-test-"));
  const client = generateClientCertificate();
  const port = useTcp ? await reserveFreePort() : 0;
  const env: NodeJS.ProcessEnv = {
    ...process.env,
    NIB_HARNESS_PLUGIN: "nib-harness-v2",
    PLUGIN_PROTOCOL_VERSIONS: "2",
    PLUGIN_CLIENT_CERT: client.certPem,
    PLUGIN_MIN_PORT: useTcp ? String(port) : "",
    PLUGIN_MAX_PORT: useTcp ? String(port) : "",
    PLUGIN_UNIX_SOCKET_DIR: useTcp ? "" : tmpDir,
    ...envOverrides,
  };
  const child = spawn(command, args, {
    env,
    stdio: ["pipe", "pipe", "pipe"],
  });
  children.push(child);
  let stdoutText = "";
  let stderrText = "";
  let handshakeEmitted = false;
  let resolveHandshake!: (line: string) => void;
  const handshakePromise = new Promise<string>((resolve) => {
    resolveHandshake = resolve;
  });
  child.stdout?.on("data", (chunk) => {
    stdoutText += chunk.toString();
    if (!handshakeEmitted) {
      const index = stdoutText.indexOf("\n");
      if (index !== -1) {
        handshakeEmitted = true;
        resolveHandshake(stdoutText.slice(0, index));
      }
    }
  });
  child.stderr?.on("data", (chunk) => {
    stderrText += chunk.toString();
  });
  child.once("exit", () => {
    if (!handshakeEmitted) {
      handshakeEmitted = true;
      resolveHandshake("");
    }
  });
  const handshakeLine = await handshakePromise;
  if (handshakeLine === "") {
    throw new Error(`plugin exited before handshake: ${stderrText}`);
  }
  const fields = parseHandshake(handshakeLine);
  let target: string;
  if (fields[2] === "tcp") {
    target = fields[3].startsWith("0.0.0.0:")
      ? `127.0.0.1:${fields[3].slice("0.0.0.0:".length)}`
      : fields[3];
  } else {
    target = `unix://${fields[3]}`;
  }
  const credentials = buildClientCredentials(fields[5], client);
  return {
    child,
    handshakeLine,
    handshakeFields: fields,
    socketPath: fields[2] === "unix" ? fields[3] : "",
    target,
    credentials,
    tmpDir,
    stderr: () => stderrText,
    stdout: () => stdoutText,
  };
}

async function startEcho(
  envOverrides: Record<string, string> = {},
  useTcp = false,
  launch?: { command: string; args: string[] },
): Promise<StartedPlugin> {
  const entry = path.join(packageRoot(), "dist", "examples", "echo-harness.js");
  return startPlugin(
    launch?.command ?? process.execPath,
    launch?.args ?? [entry],
    envOverrides,
    useTcp,
  );
}

function createHarnessClient(started: StartedPlugin): any {
  const harness = loadHarnessPackage(repoProtoDir());
  return new harness.nib.harness.v2.AgentHarness(
    started.target,
    started.credentials,
    grpcClientOptions(),
  );
}

function callUnary<T>(client: any, method: string, request: unknown): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    client[method](request, (err: grpc.ServiceError | null, response: T) => {
      if (err) {
        reject(err);
        return;
      }
      resolve(response);
    });
  });
}

interface TurnPolicy {
  onPreToolUse?: (request: any) => {
    allow?: boolean;
    denyReason?: string;
    additionalContext?: string;
  };
  onPostToolUse?: (request: any) => { additionalContext?: string };
  onInvokeHostTool?: (request: any) => {
    resultType?: number;
    textResultForLlm?: string;
    handlerError?: string;
  };
}

interface TurnOutcome {
  frames: any[];
  turnResult?: any;
  status?: grpc.StatusObject;
  streamError?: unknown;
  ended: boolean;
}

interface CallTracker {
  frames: any[];
  turnResult?: any;
  status?: grpc.StatusObject;
  streamError?: unknown;
  ended: boolean;
  done: Promise<TurnOutcome>;
}

function trackCall(
  call: any,
  timeoutMs: number,
  policy: TurnPolicy = {},
  respondToHooks = true,
): CallTracker {
  const tracker: CallTracker = {
    frames: [],
    ended: false,
    done: undefined as unknown as Promise<TurnOutcome>,
  };
  tracker.done = new Promise<TurnOutcome>((resolve, reject) => {
    let settled = false;
    const timer = setTimeout(() => {
      if (settled) {
        return;
      }
      settled = true;
      try {
        call.cancel();
      } catch {
        // ignore cancel failure
      }
      reject(new Error(`RunTurn timed out after ${timeoutMs}ms`));
    }, timeoutMs);
    const finish = () => {
      if (settled || !tracker.status) {
        return;
      }
      if (tracker.status.code === grpc.status.OK && !tracker.ended) {
        return;
      }
      settled = true;
      clearTimeout(timer);
      resolve({
        frames: tracker.frames,
        turnResult: tracker.turnResult,
        status: tracker.status,
        streamError: tracker.streamError,
        ended: tracker.ended,
      });
    };
    call.on("data", (frame: any) => {
      tracker.frames.push(frame);
      try {
        if (!respondToHooks) {
          if (frame.turnResult) {
            tracker.turnResult = frame.turnResult;
          }
          return;
        }
        if (frame.preToolUse) {
          const decision = policy.onPreToolUse?.(frame.preToolUse) ?? {};
          call.write(
            {
              preToolUseDecision: {
                hookCallId: frame.preToolUse.hookCallId,
                allow: decision.allow ?? true,
                denyReason: decision.denyReason ?? "",
                additionalContext: decision.additionalContext ?? "",
              },
            },
            () => undefined,
          );
        } else if (frame.postToolUse) {
          const ack = policy.onPostToolUse?.(frame.postToolUse) ?? {};
          call.write(
            {
              postToolUseAck: {
                hookCallId: frame.postToolUse.hookCallId,
                additionalContext: ack.additionalContext ?? "",
              },
            },
            () => undefined,
          );
        } else if (frame.invokeHostTool) {
          const response = policy.onInvokeHostTool?.(frame.invokeHostTool) ?? {};
          call.write(
            {
              invokeHostToolResponse: {
                toolCallId: frame.invokeHostTool.toolCallId,
                resultType: response.resultType ?? 1,
                textResultForLlm: response.textResultForLlm ?? "",
                handlerError: response.handlerError ?? "",
              },
            },
            () => undefined,
          );
        } else if (frame.turnResult) {
          tracker.turnResult = frame.turnResult;
        }
      } catch (err) {
        tracker.streamError = err;
      }
    });
    call.on("error", (err: unknown) => {
      tracker.streamError = err;
    });
    call.on("end", () => {
      tracker.ended = true;
      setImmediate(finish);
    });
    call.on("status", (status: grpc.StatusObject) => {
      tracker.status = status;
      setImmediate(finish);
    });
  });
  return tracker;
}

function runTurnWithPolicy(
  client: any,
  start: Record<string, unknown>,
  policy: TurnPolicy = {},
  options: {
    halfClose?: boolean;
    timeoutMs?: number;
    deadlineMs?: number;
    respondToHooks?: boolean;
  } = {},
): { call: any; track: CallTracker } {
  const timeoutMs = options.timeoutMs ?? 20000;
  const call = client.runTurn(new grpc.Metadata(), {
    deadline: Date.now() + (options.deadlineMs ?? timeoutMs),
  });
  const track = trackCall(call, timeoutMs, policy, options.respondToHooks ?? true);
  call.write({ startTurn: start }, () => undefined);
  if (options.halfClose) {
    call.end();
  }
  return { call, track };
}

async function openProviderSession(
  client: any,
  sessionId: string,
  baseUrl: string,
  workingDirectory: string,
  options: { wireApi?: string; extra?: Record<string, unknown> } = {},
): Promise<any> {
  return callUnary<any>(client, "openSession", {
    sessionId,
    workingDirectory,
    provider: {
      type: "openai",
      baseUrl,
      wireApi: options.wireApi ?? "chat_completions",
      modelId: "echo-model",
    },
    ...(options.extra ?? {}),
  });
}

function isProcessAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

async function waitUntilNotAlive(pid: number, timeoutMs: number): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    if (!isProcessAlive(pid)) {
      return;
    }
    await new Promise((resolve) => setTimeout(resolve, 25));
  }
}

describe("TypeScript plugin handshake and AutoMTLS", () => {
  it("emits a valid 6-field handshake, serves health, and shuts down cleanly", async () => {
    const started = await startEcho();
    expect(started.handshakeFields[2]).toBe("unix");
    expect(path.isAbsolute(started.handshakeFields[3])).toBe(true);
    expect(fs.existsSync(started.handshakeFields[3])).toBe(true);

    const health = loadHealthPackage(repoProtoDir());
    const response = await checkHealth(health, started.target, started.credentials, "plugin");
    expect(response.status).toBe(1);
    const empty = await checkHealth(health, started.target, started.credentials, "");
    expect(empty.status).toBe(1);
    await expect(
      checkHealth(health, started.target, started.credentials, "agent_harness"),
    ).rejects.toThrow();

    await shutdownPlugin(started.target, started.credentials);
    const exit = await waitForExit(started.child);
    expect(exit.code).toBe(0);
    expect(fs.existsSync(started.socketPath)).toBe(false);
  });

  it("supports TCP mode when PLUGIN_MIN_PORT == PLUGIN_MAX_PORT and cleans env", async () => {
    const started = await startEcho({}, true);
    expect(started.handshakeFields[2]).toBe("tcp");
    expect(started.handshakeFields[3]).toMatch(/^0\.0\.0\.0:\d+$/);
    const health = loadHealthPackage(repoProtoDir());
    const response = await checkHealth(health, started.target, started.credentials, "plugin");
    expect(response.status).toBe(1);
    await shutdownPlugin(started.target, started.credentials);
    const exit = await waitForExit(started.child);
    expect(exit.code).toBe(0);
  });

  it("fails closed on cookie mismatch without emitting a handshake", async () => {
    const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-bad-"));
    const entry = path.join(packageRoot(), "dist", "examples", "echo-harness.js");
    const client = generateClientCertificate();
    const child = spawn(process.execPath, [entry], {
      env: {
        ...process.env,
        NIB_HARNESS_PLUGIN: "wrong-cookie",
        PLUGIN_PROTOCOL_VERSIONS: "2",
        PLUGIN_CLIENT_CERT: client.certPem,
        PLUGIN_UNIX_SOCKET_DIR: tmpDir,
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    children.push(child);
    let stdout = "";
    child.stdout?.on("data", (chunk) => {
      stdout += chunk.toString();
    });
    const exit = await waitForExit(child);
    expect(exit.code).not.toBe(0);
    expect(stdout).toBe("");
  });

  it("scrubs runtime env and redirects application logs so stdout stays handshake-only", async () => {
    const fixture = path.join(
      packageRoot(),
      "tests",
      "fixtures",
      "instrumented-plugin.js",
    );
    const started = await startPlugin(
      process.execPath,
      [fixture],
      { NIB_TEST_SENTINEL: "kept-value" },
      false,
    );
    const client = createHarnessClient(started);
    const caps = await callUnary<any>(client, "getCapabilities", {});
    expect(caps.harnessName).toBe("instrumented-harness");
    expect(caps.supportedProviderTypes).toContain("COOKIE_SCRUBBED");
    expect(caps.supportedProviderTypes).not.toContain("COOKIE_LEAK");
    expect(caps.supportedProviderTypes).toContain("PLUGIN_KEYS:");
    expect(caps.supportedProviderTypes).toContain("SENTINEL:kept-value");
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
    expect(started.stdout()).toBe(`${started.handshakeLine}\n`);
    expect(started.stdout()).not.toContain("APP_LOG_AFTER_HANDSHAKE");
    expect(started.stderr()).toContain("APP_LOG_AFTER_HANDSHAKE");
    expect(started.stderr()).not.toMatch(/PLUGIN_CLIENT_CERT_PEM_BEGIN/);
  });

  it("fails TCP mode closed when client cert is missing", async () => {
    const port = await reserveFreePort();
    const entry = path.join(packageRoot(), "dist", "examples", "echo-harness.js");
    const child = spawn(process.execPath, [entry], {
      env: {
        ...process.env,
        NIB_HARNESS_PLUGIN: "nib-harness-v2",
        PLUGIN_PROTOCOL_VERSIONS: "2",
        PLUGIN_CLIENT_CERT: "",
        PLUGIN_MIN_PORT: String(port),
        PLUGIN_MAX_PORT: String(port),
        PLUGIN_UNIX_SOCKET_DIR: "",
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    children.push(child);
    let stdout = "";
    child.stdout?.on("data", (chunk) => {
      stdout += chunk.toString();
    });
    const exit = await waitForExit(child);
    expect(exit.code).not.toBe(0);
    expect(stdout).toBe("");
  });
});

describe("TypeScript SDK transport selection", () => {
  it("selects container TCP, Windows loopback TCP, and POSIX unix transports", () => {
    expect(selectServeTransport({ containerTCP: true, port: 4321 }, {}, "linux")).toEqual({
      network: "tcp",
      host: "0.0.0.0",
      port: 4321,
      socketDir: "",
    });
    expect(selectServeTransport({ containerTCP: false, port: 0 }, {}, "win32")).toEqual({
      network: "tcp",
      host: "127.0.0.1",
      port: 0,
      socketDir: "",
    });
    expect(
      selectServeTransport(
        { containerTCP: false, port: 0 },
        { PLUGIN_UNIX_SOCKET_DIR: "/tmp/nib-sock" },
        "linux",
      ),
    ).toEqual({
      network: "unix",
      host: "",
      port: 0,
      socketDir: "/tmp/nib-sock",
    });
  });

  it("advertises an ephemeral loopback TCP port for default Windows launches", async () => {
    const fixture = path.join(
      packageRoot(),
      "tests",
      "fixtures",
      "win32-default-plugin.js",
    );
    const started = await startPlugin(process.execPath, [fixture], {}, false);
    expect(started.handshakeFields[2]).toBe("tcp");
    const match = started.handshakeFields[3].match(/^127\.0\.0\.1:(\d+)$/);
    expect(match).not.toBeNull();
    expect(Number(match![1])).toBeGreaterThan(0);
    const health = loadHealthPackage(repoProtoDir());
    const response = await checkHealth(
      health,
      started.target,
      started.credentials,
      "plugin",
    );
    expect(response.status).toBe(1);
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it("refuses default Windows TCP launch when AutoMTLS client cert is missing", async () => {
    const fixture = path.join(
      packageRoot(),
      "tests",
      "fixtures",
      "win32-default-plugin.js",
    );
    const child = spawn(process.execPath, [fixture], {
      env: {
        ...process.env,
        NIB_HARNESS_PLUGIN: "nib-harness-v2",
        PLUGIN_PROTOCOL_VERSIONS: "2",
        PLUGIN_CLIENT_CERT: "",
        PLUGIN_MIN_PORT: "",
        PLUGIN_MAX_PORT: "",
        PLUGIN_UNIX_SOCKET_DIR: "",
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    children.push(child);
    let stdout = "";
    let stderr = "";
    child.stdout?.on("data", (chunk) => {
      stdout += chunk.toString();
    });
    child.stderr?.on("data", (chunk) => {
      stderr += chunk.toString();
    });
    const exit = await waitForExit(child, 2000);
    expect(exit.code).not.toBe(0);
    expect(stdout).toBe("");
    expect(stderr).toContain("PLUGIN_CLIENT_CERT is required");
  });
});

describe("TypeScript SDK launchers and npm bin", () => {
  it("points npm bin at the Node executable and resolves through an npm .bin link", async () => {
    const dir = packageRoot();
    const pkg = JSON.parse(fs.readFileSync(path.join(dir, "package.json"), "utf8"));
    expect(pkg.bin).toEqual({ "nib-harness-echo": "bin/nib-harness-echo.js" });
    const nodeEntry = path.join(dir, "bin", "nib-harness-echo.js");
    const nodeSource = fs.readFileSync(nodeEntry, "utf8");
    expect(nodeSource.startsWith("#!/usr/bin/env node\n")).toBe(true);
    expect(nodeSource).toContain('require("../dist/examples/echo-harness.js").main()');
    if (process.platform !== "win32") {
      expect(fs.statSync(nodeEntry).mode & 0o111).not.toBe(0);
    }
    const health = loadHealthPackage(repoProtoDir());
    const direct = await startEcho({}, false, {
      command: process.execPath,
      args: [nodeEntry],
    });
    expect(
      (await checkHealth(health, direct.target, direct.credentials, "plugin")).status,
    ).toBe(1);
    await shutdownPlugin(direct.target, direct.credentials);
    expect((await waitForExit(direct.child)).code).toBe(0);

    if (process.platform !== "win32") {
      const binDir = path.join(
        fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-npm-bin-")),
        "node_modules",
        ".bin",
      );
      fs.mkdirSync(binDir, { recursive: true });
      const link = path.join(binDir, "nib-harness-echo");
      fs.symlinkSync(nodeEntry, link);
      const linked = await startEcho({}, false, { command: link, args: [] });
      expect(
        (await checkHealth(health, linked.target, linked.credentials, "plugin")).status,
      ).toBe(1);
      await shutdownPlugin(linked.target, linked.credentials);
      expect((await waitForExit(linked.child)).code).toBe(0);
    }
  });

  it("keeps the direct POSIX and Windows blueprint launchers working", async () => {
    const dir = packageRoot();
    const posixPath = path.join(dir, "bin", "nib-harness-echo");
    const cmdPath = `${posixPath}.cmd`;
    const posixSource = fs.readFileSync(posixPath, "utf8");
    const cmdSource = fs.readFileSync(cmdPath, "utf8");
    expect(posixSource.startsWith("#!/bin/sh\n")).toBe(true);
    expect(posixSource).toContain("echo-harness.js");
    expect(cmdSource).toContain("node");
    expect(cmdSource).toContain("echo-harness.js");
    const health = loadHealthPackage(repoProtoDir());
    if (process.platform === "win32") {
      const launched = await startEcho({}, false, {
        command: "cmd.exe",
        args: ["/c", cmdPath],
      });
      expect(
        (await checkHealth(health, launched.target, launched.credentials, "plugin")).status,
      ).toBe(1);
      await shutdownPlugin(launched.target, launched.credentials);
      expect((await waitForExit(launched.child)).code).toBe(0);
    } else {
      expect(fs.statSync(posixPath).mode & 0o111).not.toBe(0);
      const launched = await startEcho({}, false, { command: posixPath, args: [] });
      expect(
        (await checkHealth(health, launched.target, launched.credentials, "plugin")).status,
      ).toBe(1);
      await shutdownPlugin(launched.target, launched.credentials);
      expect((await waitForExit(launched.child)).code).toBe(0);
    }
  });

  it.skipIf(process.platform !== "win32")(
    "connects a default Windows go-plugin client through the direct .cmd launcher",
    async () => {
      const cmdPath = path.join(packageRoot(), "bin", "nib-harness-echo.cmd");
      const started = await startEcho({}, false, {
        command: "cmd.exe",
        args: ["/c", cmdPath],
      });
      expect(started.handshakeFields[2]).toBe("tcp");
      expect(started.handshakeFields[3]).toMatch(/^127\.0\.0\.1:\d+$/);
      const health = loadHealthPackage(repoProtoDir());
      expect(
        (await checkHealth(health, started.target, started.credentials, "plugin")).status,
      ).toBe(1);
      await shutdownPlugin(started.target, started.credentials);
      expect((await waitForExit(started.child)).code).toBe(0);
    },
  );
});

describe("TypeScript SDK RunTurn protocol behavior", () => {
  it.each(["sync", "async"])(
    "returns a non-OK gRPC status for %s RunTurn handler failures",
    async (mode) => {
      const fixture = path.join(
        packageRoot(),
        "tests",
        "fixtures",
        "run-turn-error-plugin.js",
      );
      const started = await startPlugin(
        process.execPath,
        [fixture],
        { RUN_TURN_FAIL_MODE: mode },
        false,
      );
      const client = createHarnessClient(started);
      const { track } = runTurnWithPolicy(
        client,
        { sessionId: "s", turnId: "t", prompt: "hi" },
        {},
        { halfClose: true, timeoutMs: 8000, deadlineMs: 3000 },
      );
      const outcome = await track.done;
      expect(outcome.status?.code).toBe(grpc.status.INTERNAL);
      expect(outcome.status?.code).not.toBe(grpc.status.DEADLINE_EXCEEDED);
      expect(outcome.status?.details ?? "").toContain(`${mode} run turn boom`);
      client.close();
      await shutdownPlugin(started.target, started.credentials);
      expect((await waitForExit(started.child)).code).toBe(0);
    },
  );

  it("returns TurnResult and closes the server stream to EOF for a completed Chat turn", async () => {
    const sse = await startSseServer(() => ({
      events: [
        chatSseEvent({ content: "normal answer" }),
        chatSseEvent({}, "stop"),
        chatSseDone(),
      ],
    }));
    sseServers.push(sse);
    const started = await startEcho();
    const client = createHarnessClient(started);
    const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-eof-"));
    const open = await openProviderSession(client, "eof-session", sse.baseUrl, workspace);
    expect(open.error).toBeFalsy();
    const { track } = runTurnWithPolicy(
      client,
      { sessionId: "eof-session", turnId: "turn-eof", prompt: "hi" },
      {},
      { halfClose: true, timeoutMs: 10000 },
    );
    const outcome = await track.done;
    expect(outcome.status?.code).toBe(grpc.status.OK);
    expect(outcome.ended).toBe(true);
    expect(outcome.turnResult).toBeDefined();
    expect(outcome.turnResult.finalContent).toBe("normal answer");
    expect(outcome.turnResult.error).toBeFalsy();
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it("prevents builtin workspace mutation when AbortTurn races an in-flight allow decision", async () => {
    const sse = await startSseServer(() => ({
      events: chatToolCallSse("call-write", "write_file", {
        path: "marker.txt",
        content: "mutated",
      }),
    }));
    sseServers.push(sse);
    const started = await startEcho();
    const client = createHarnessClient(started);
    const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-abort-"));
    const sessionId = "abort-session";
    const turnId = "abort-turn";
    await openProviderSession(client, sessionId, sse.baseUrl, workspace);
    const { call, track } = runTurnWithPolicy(
      client,
      {
        sessionId,
        turnId,
        prompt: "mutate",
      },
      {},
      { respondToHooks: false },
    );
    const preToolSeen = new Promise<any>((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error("no preToolUse observed")), 8000);
      const poll = () => {
        const frame = track.frames.find((candidate) => candidate.preToolUse);
        if (frame) {
          clearTimeout(timer);
          resolve(frame.preToolUse);
          return;
        }
        if (track.ended) {
          clearTimeout(timer);
          reject(new Error("stream ended before preToolUse"));
          return;
        }
        setTimeout(poll, 10);
      };
      call.on("end", () => {
        clearTimeout(timer);
        reject(new Error("stream ended before preToolUse"));
      });
      poll();
    });
    const preTool = await preToolSeen;
    await callUnary(client, "abortTurn", { sessionId, turnId });
    await new Promise((resolve) => setTimeout(resolve, 20));
    try {
      call.write(
        {
          preToolUseDecision: {
            hookCallId: preTool.hookCallId,
            allow: true,
            denyReason: "",
            additionalContext: "",
          },
        },
        () => undefined,
      );
    } catch {
      // stream may already be closing
    }
    const outcome = await track.done;
    expect(outcome.turnResult).toBeDefined();
    expect(outcome.turnResult.error?.message ?? "").toMatch(/aborted/i);
    expect(fs.existsSync(path.join(workspace, "marker.txt"))).toBe(false);
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it("routes the builtin read_file instead of a namespaced host tool with the same bare name", async () => {
    const sse = await startSseServer((_body, index) => {
      if (index === 0) {
        return {
          events: chatToolCallSse("call-read", "read_file", {
            path: "workspace-file.txt",
          }),
        };
      }
      return {
        events: [
          chatSseEvent({ content: "completed" }),
          chatSseEvent({}, "stop"),
          chatSseDone(),
        ],
      };
    });
    sseServers.push(sse);
    const started = await startEcho();
    const client = createHarnessClient(started);
    const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-collision-"));
    fs.writeFileSync(
      path.join(workspace, "workspace-file.txt"),
      "builtin workspace content",
      "utf8",
    );
    const open = await openProviderSession(
      client,
      "collision-session",
      sse.baseUrl,
      workspace,
      {
        extra: {
          hostToolNamespace: "custom_tools",
          hostTools: [
            {
              name: "read_file",
              description: "host artifact reader",
              parametersJsonSchema: Buffer.from(
                JSON.stringify({
                  type: "object",
                  properties: { path: { type: "string" } },
                }),
              ),
            },
          ],
        },
      },
    );
    expect(open.error).toBeFalsy();
    const preToolNames: string[] = [];
    const hostInvokes: any[] = [];
    const { track } = runTurnWithPolicy(
      client,
      {
        sessionId: "collision-session",
        turnId: "turn-collision",
        prompt: "read",
      },
      {
        onPreToolUse: (request) => {
          preToolNames.push(request.toolName);
          return { allow: true };
        },
        onInvokeHostTool: (request) => {
          hostInvokes.push(request);
          return { resultType: 1, textResultForLlm: "host result" };
        },
      },
      { timeoutMs: 10000 },
    );
    const outcome = await track.done;
    expect(outcome.status?.code).toBe(grpc.status.OK);
    expect(preToolNames).toEqual(["read_file"]);
    expect(hostInvokes).toHaveLength(0);
    expect(outcome.frames.some((frame) => frame.invokeHostTool)).toBe(false);
    expect(outcome.turnResult?.finalContent).toBe("completed");
    expect(outcome.turnResult?.error).toBeFalsy();
    const firstTools = (sse.requests[0]?.body?.tools ?? []).map(
      (tool: any) => tool.function?.name,
    );
    expect(firstTools).toContain("read_file");
    expect(firstTools).toContain("mcp__custom_tools__read_file");
    const secondMessages = sse.requests[1]?.body?.messages ?? [];
    const toolMessages = secondMessages.filter((message: any) => message.role === "tool");
    expect(toolMessages).toHaveLength(1);
    expect(toolMessages[0].content).toContain("builtin workspace content");
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it.skipIf(process.platform === "win32")(
    "terminates the shell tool process tree before Shutdown exits the plugin",
    async () => {
      const command = "sleep 30 & echo CHILD_PID:$!; wait";
      const sse = await startSseServer(() => ({
        events: chatToolCallSse("call-shell", "run_shell", { command }),
      }));
      sseServers.push(sse);
      const started = await startEcho();
      const client = createHarnessClient(started);
      const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-shell-"));
      const sessionId = "shell-session";
      const turnId = "shell-turn";
      await openProviderSession(client, sessionId, sse.baseUrl, workspace);
      const call = client.runTurn(new grpc.Metadata(), {
        deadline: Date.now() + 15000,
      });
      let preToolSeen = false;
      const childPidSeen = new Promise<number>((resolve, reject) => {
        const timer = setTimeout(
          () => reject(new Error("shell output without CHILD_PID observed")),
          10000,
        );
        call.on("data", (frame: any) => {
          if (frame.preToolUse && !preToolSeen) {
            preToolSeen = true;
            call.write(
              {
                preToolUseDecision: {
                  hookCallId: frame.preToolUse.hookCallId,
                  allow: true,
                  denyReason: "",
                  additionalContext: "",
                },
              },
              () => undefined,
            );
          }
          if (
            frame.event &&
            frame.event.kind === 9 &&
            typeof frame.event.text === "string"
          ) {
            const match = frame.event.text.match(/CHILD_PID:(\d+)/);
            if (match) {
              clearTimeout(timer);
              resolve(Number(match[1]));
            }
          }
        });
        call.on("error", () => undefined);
      });
      call.write(
        {
          startTurn: {
            sessionId,
            turnId,
            prompt: "start shell",
          },
        },
        () => undefined,
      );
      const pid = await childPidSeen;
      try {
        expect(isProcessAlive(pid)).toBe(true);
        await shutdownPlugin(started.target, started.credentials);
        expect((await waitForExit(started.child, 10000)).code).toBe(0);
        await waitUntilNotAlive(pid, 3000);
        expect(isProcessAlive(pid)).toBe(false);
      } finally {
        if (isProcessAlive(pid)) {
          try {
            process.kill(pid, "SIGKILL");
          } catch {
            // ignore cleanup failure
          }
        }
      }
      try {
        call.cancel();
      } catch {
        // ignore cancel failure
      }
      client.close();
    },
  );

  it("returns a turn error when a Chat provider stream ends without finish_reason", async () => {
    const sse = await startSseServer(() => ({
      events: [chatSseEvent({ content: "partial output only" })],
    }));
    sseServers.push(sse);
    const started = await startEcho();
    const client = createHarnessClient(started);
    const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-chat-eof-"));
    await openProviderSession(client, "chat-incomplete", sse.baseUrl, workspace);
    const { track } = runTurnWithPolicy(
      client,
      {
        sessionId: "chat-incomplete",
        turnId: "turn-chat-incomplete",
        prompt: "hi",
      },
      {},
      { timeoutMs: 10000 },
    );
    const outcome = await track.done;
    expect(outcome.turnResult).toBeDefined();
    expect(outcome.turnResult.error?.message ?? "").toContain("without finish_reason");
    expect(outcome.turnResult.finalContent).toBe("");
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it("returns a turn error when a Responses stream reports response.incomplete", async () => {
    const sse = await startSseServer(() => ({
      events: [
        responsesSseEvent("response.output_text.delta", {
          delta: "partial output only",
        }),
        responsesSseEvent("response.incomplete", {
          response: {
            status: "incomplete",
            incomplete_details: { reason: "max_output_tokens" },
          },
        }),
      ],
    }));
    sseServers.push(sse);
    const started = await startEcho();
    const client = createHarnessClient(started);
    const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-resp-inc-"));
    await openProviderSession(client, "responses-incomplete", sse.baseUrl, workspace, {
      wireApi: "responses",
    });
    const { track } = runTurnWithPolicy(
      client,
      {
        sessionId: "responses-incomplete",
        turnId: "turn-responses-incomplete",
        prompt: "hi",
      },
      {},
      { timeoutMs: 10000 },
    );
    const outcome = await track.done;
    expect(outcome.turnResult).toBeDefined();
    expect(outcome.turnResult.error?.message ?? "").toContain("incomplete");
    expect(outcome.turnResult.error?.message ?? "").toContain("max_output_tokens");
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it("returns a turn error when a Responses stream ends without response.completed", async () => {
    const sse = await startSseServer(() => ({
      events: [
        responsesSseEvent("response.output_text.delta", {
          delta: "partial output only",
        }),
      ],
    }));
    sseServers.push(sse);
    const started = await startEcho();
    const client = createHarnessClient(started);
    const workspace = fs.mkdtempSync(path.join(os.tmpdir(), "nib-ts-resp-eof-"));
    await openProviderSession(client, "responses-eof", sse.baseUrl, workspace, {
      wireApi: "responses",
    });
    const { track } = runTurnWithPolicy(
      client,
      {
        sessionId: "responses-eof",
        turnId: "turn-responses-eof",
        prompt: "hi",
      },
      {},
      { timeoutMs: 10000 },
    );
    const outcome = await track.done;
    expect(outcome.turnResult).toBeDefined();
    expect(outcome.turnResult.error?.message ?? "").toContain("response.completed");
    expect(outcome.turnResult.finalContent).toBe("");
    client.close();
    await shutdownPlugin(started.target, started.credentials);
    expect((await waitForExit(started.child)).code).toBe(0);
  });

  it("completes Chat and Responses turns on explicit terminal markers", async () => {
    const scenarios = [
      {
        name: "chat",
        wireApi: "chat_completions",
        events: [
          chatSseEvent({ content: "chat answer" }),
          chatSseEvent({}, "stop"),
          chatSseDone(),
        ],
        expected: "chat answer",
      },
      {
        name: "responses",
        wireApi: "responses",
        events: [
          responsesSseEvent("response.output_text.delta", {
            delta: "responses answer",
          }),
          responsesSseEvent("response.completed", {
            response: { status: "completed", output: [] },
          }),
        ],
        expected: "responses answer",
      },
    ];
    for (const scenario of scenarios) {
      const sse = await startSseServer(() => ({ events: scenario.events }));
      sseServers.push(sse);
      const started = await startEcho();
      const client = createHarnessClient(started);
      const workspace = fs.mkdtempSync(
        path.join(os.tmpdir(), `nib-ts-ok-${scenario.name}-`),
      );
      const sessionId = `ok-${scenario.name}`;
      await openProviderSession(client, sessionId, sse.baseUrl, workspace, {
        wireApi: scenario.wireApi,
      });
      const { track } = runTurnWithPolicy(
        client,
        { sessionId, turnId: `turn-${scenario.name}`, prompt: "hi" },
        {},
        { timeoutMs: 10000 },
      );
      const outcome = await track.done;
      expect(outcome.turnResult?.error).toBeFalsy();
      expect(outcome.turnResult?.finalContent).toBe(scenario.expected);
      client.close();
      await shutdownPlugin(started.target, started.credentials);
      expect((await waitForExit(started.child)).code).toBe(0);
    }
  });
});
