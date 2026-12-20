import { describe, expect, it } from "vitest";
import {
  PipeChannel,
  TurnForwarder,
  TurnAbortedError,
  buildCapabilities,
  hostToolPrefix,
  isHostTool,
  isHostToolName,
  normalizeHostToolNamespace,
  qualifyHostToolName,
  restoreHostToolName,
  ToolCategory,
} from "../src";
import { createEchoHarness } from "../examples/echo-harness";

interface Frame {
  [key: string]: any;
}

function makeHost() {
  const outbound = new PipeChannel<Frame>();
  const inbound = new PipeChannel<Frame>();
  const forwarder = new TurnForwarder({
    writer: (frame) => void outbound.push(frame),
    preFlushHook: async () => {},
  });
  return { outbound, inbound, forwarder };
}

async function flushPending(): Promise<void> {
  await new Promise((resolve) => setImmediate(resolve));
}

describe("buildCapabilities", () => {
  it("accepts a valid capability manifest", () => {
    const caps = buildCapabilities({
      harnessName: "echo",
      harnessVersion: "1.0.0",
      protocolVersion: 2,
      builtinTools: [
        { name: "read_file", description: "read", category: ToolCategory.Read },
        { name: "run_shell", description: "run", category: ToolCategory.Exec },
      ],
      supportedProviderTypes: ["openai"],
    } as any);
    expect(caps.builtinTools.map((t) => t.name)).toEqual(["read_file", "run_shell"]);
    expect(caps.protocolVersion).toBe(2);
  });

  it.each([
    ["wrong protocol", { harnessName: "x", harnessVersion: "1", protocolVersion: 1, builtinTools: [{ name: "a", category: 1 }] }],
    ["empty name", { harnessName: "", harnessVersion: "1", protocolVersion: 2, builtinTools: [{ name: "a", category: 1 }] }],
    ["empty version", { harnessName: "x", harnessVersion: "", protocolVersion: 2, builtinTools: [{ name: "a", category: 1 }] }],
    [
      "empty tool name",
      { harnessName: "x", harnessVersion: "1", protocolVersion: 2, builtinTools: [{ name: "", category: 1 }] },
    ],
    [
      "duplicate tool name",
      {
        harnessName: "x",
        harnessVersion: "1",
        protocolVersion: 2,
        builtinTools: [
          { name: "a", category: 1 },
          { name: "a", category: 2 },
        ],
      },
    ],
    [
      "unspecified category",
      { harnessName: "x", harnessVersion: "1", protocolVersion: 2, builtinTools: [{ name: "a", category: 0 }] },
    ],
    [
      "out-of-range category",
      { harnessName: "x", harnessVersion: "1", protocolVersion: 2, builtinTools: [{ name: "a", category: 99 }] },
    ],
  ])("rejects %s", (_label, manifest) => {
    expect(() => buildCapabilities(manifest as any)).toThrow();
  });
});

describe("host tool namespace helpers", () => {
  it("defaults empty namespace to nib_host and builds dynamic prefix", () => {
    expect(normalizeHostToolNamespace("")).toBe("nib_host");
    expect(normalizeHostToolNamespace("  nib_verify ")).toBe("nib_verify");
    expect(hostToolPrefix("nib_verify")).toBe("mcp__nib_verify__");
    expect(isHostToolName("mcp__nib_verify__verify_complete_task")).toBe(true);
    expect(isHostTool("mcp__nib_verify__verify_complete_task", "nib_verify")).toBe(true);
    expect(isHostTool("mcp__nib_host__x", "nib_verify")).toBe(false);
  });

  it("qualifies and restores without double-prefixing", () => {
    expect(qualifyHostToolName("verify_complete_task", "nib_verify")).toBe(
      "mcp__nib_verify__verify_complete_task",
    );
    expect(qualifyHostToolName("mcp__nib_verify__verify_complete_task", "nib_verify")).toBe(
      "mcp__nib_verify__verify_complete_task",
    );
    expect(restoreHostToolName("mcp__nib_verify__verify_complete_task", "nib_verify")).toBe(
      "verify_complete_task",
    );
    expect(restoreHostToolName("builtin", "nib_verify")).toBe("builtin");
  });
});

describe("PipeChannel", () => {
  it("preserves FIFO order and drains into a bounded queue", async () => {
    const channel = new PipeChannel<number>(2);
    channel.push(1);
    channel.push(2);
    channel.push(3);
    expect(await channel.read()).toBe(1);
    expect(await channel.read()).toBe(2);
    channel.push(4);
    channel.push(5);
    expect(channel.drain()).toEqual([3, 4, 5]);
    expect(channel.length).toBe(0);
    channel.close();
    expect(await channel.read()).toBeUndefined();
  });
});

describe("TurnForwarder", () => {
  it("emits model step started with kind 18 and preserves empty tool_call_id", async () => {
    const { forwarder, outbound } = makeHost();
    await forwarder.handleHostFrame({
      startTurn: { turnId: "turn-1", prompt: "hi", hostToolNamespace: "nib_verify" },
    });
    await forwarder.emitModelStepStarted({ messageId: "m1", text: "step" });
    const prePromise = forwarder.observePreTool({
      toolName: "run_shell",
      toolCallId: "",
      argumentsJson: "{}",
    });
    await flushPending();
    const frames = outbound.drain();
    expect(frames.some((f) => f.event?.kind === 18)).toBe(true);
    const preFrame = frames.find((f) => f.preToolUse);
    expect(preFrame?.preToolUse.toolCallId).toBe("");
    await forwarder.handleHostFrame({
      preToolUseDecision: { hookCallId: preFrame!.preToolUse.hookCallId, allow: true },
    });
    await prePromise;
  });

  it("generates unique hook_call_id for pre/post tool RPC frames", async () => {
    const { forwarder, outbound, inbound } = makeHost();
    const prePromise = forwarder.observePreTool({
      toolName: "read_file",
      toolCallId: "call-1",
      argumentsJson: "{}",
    });
    await flushPending();
    const preFrame = outbound.drain().find((f) => f.preToolUse);
    expect(preFrame?.preToolUse.hookCallId).toMatch(/^hook-/);
    expect(preFrame?.preToolUse.toolCallId).toBe("call-1");
    await forwarder.handleHostFrame({
      preToolUseDecision: {
        hookCallId: preFrame!.preToolUse.hookCallId,
        allow: false,
        denyReason: "blocked",
        additionalContext: "policy",
      },
    });
    const pre = await prePromise;
    expect(pre.allow).toBe(false);
    expect(pre.denyReason).toBe("blocked");
    expect(pre.additionalContext).toBe("policy");
  });

  it("orders slow preFlushHook, queued frames, and FlushAck strictly", async () => {
    const outbound = new PipeChannel<Frame>();
    let release!: () => void;
    const gate = new Promise<void>((resolve) => {
      release = resolve;
    });
    const forwarder = new TurnForwarder({
      writer: (frame) => void outbound.push(frame),
      preFlushHook: async () => gate,
    });
    const flushPromise = forwarder.handleHostFrame({
      flushRequest: { flushId: "flush-1" },
    });
    await flushPending();
    const e1 = forwarder.emitModelStepStarted({ messageId: "e1" });
    const e2 = forwarder.emitModelStepStarted({ messageId: "e2" });
    release();
    await flushPromise;
    await Promise.all([e1, e2]);
    await flushPending();
    const frames = outbound.drain();
    expect(frames[frames.length - 1].flushAck?.flushId).toBe("flush-1");
    expect(frames.filter((f) => f.event?.kind === 18)).toHaveLength(2);
    expect(frames.findIndex((f) => f.flushAck)).toBe(frames.length - 1);
  });

  it("aborts all pending RPCs with TurnAbortedError", async () => {
    const { forwarder, outbound } = makeHost();
    const prePromise = forwarder.observePreTool({
      toolName: "read_file",
      toolCallId: "c1",
      argumentsJson: "{}",
    });
    await flushPending();
    expect(outbound.drain().some((f) => f.preToolUse)).toBe(true);
    const hostCall = forwarder.invokeHostTool({
      toolName: "verify_complete_task",
      toolCallId: "call-h",
      argumentsJson: "{%INVALID%}",
    });
    await flushPending();
    const outFrames = outbound.drain();
    const hostFrame = outFrames.find((f) => f.invokeHostTool);
    expect(hostFrame?.invokeHostTool.toolName).toBe("mcp__nib_host__verify_complete_task");
    forwarder.abortPending();
    await expect(prePromise).rejects.toBeInstanceOf(TurnAbortedError);
    await expect(hostCall).rejects.toBeInstanceOf(TurnAbortedError);
  });

  it("rejects FlushRequest without FlushAck when preFlushHook fails", async () => {
    const outbound = new PipeChannel<Frame>();
    const forwarder = new TurnForwarder({
      writer: (frame) => void outbound.push(frame),
      preFlushHook: async () => {
        throw new Error("fence failed");
      },
    });
    await expect(
      forwarder.handleHostFrame({ flushRequest: { flushId: "flush-hook-fail" } }),
    ).rejects.toThrow("fence failed");
    await flushPending();
    expect(outbound.drain().some((frame) => frame.flushAck)).toBe(false);
  });

  it("rejects FlushRequest without FlushAck when an earlier event write fails", async () => {
    const outbound = new PipeChannel<Frame>();
    let writes = 0;
    const forwarder = new TurnForwarder({
      writer: async (frame) => {
        writes += 1;
        if (writes === 1) {
          throw new Error("async write failed");
        }
        await outbound.push(frame);
      },
      preFlushHook: async () => {},
    });
    const first = forwarder.emitModelStepStarted({ messageId: "first" });
    const second = forwarder.emitEvent({ kind: 10, messageId: "m", text: "done" });
    await Promise.allSettled([first, second]);
    await expect(
      forwarder.handleHostFrame({ flushRequest: { flushId: "flush-write-fail" } }),
    ).rejects.toThrow("async write failed");
    await flushPending();
    expect(outbound.drain().filter((frame) => frame.flushAck)).toHaveLength(0);
    await forwarder.close();
  });

  it("rejects FlushRequest while an earlier failed frame precedes a pending pre-tool write", async () => {
    const outbound = new PipeChannel<Frame>();
    let writes = 0;
    const forwarder = new TurnForwarder({
      writer: async (frame) => {
        writes += 1;
        if (writes === 1) {
          throw new Error("async write failed");
        }
        await outbound.push(frame);
      },
      preFlushHook: async () => {},
    });
    const first = forwarder.emitModelStepStarted({ messageId: "first" });
    const preTool = forwarder.observePreTool({
      toolName: "read_file",
      toolCallId: "c1",
      argumentsJson: "{}",
    });
    await expect(first).rejects.toThrow("async write failed");
    await expect(
      forwarder.handleHostFrame({ flushRequest: { flushId: "flush-write-fail" } }),
    ).rejects.toThrow("async write failed");
    await flushPending();
    expect(outbound.drain().filter((frame) => frame.flushAck)).toHaveLength(0);
    forwarder.abortPending(new Error("cleanup"));
    await expect(preTool).rejects.toThrow("cleanup");
    await forwarder.close();
  });

  it.each([
    [
      "pre-tool",
      (forwarder: TurnForwarder) =>
        forwarder.observePreTool({
          toolName: "read_file",
          toolCallId: "c1",
          argumentsJson: "{}",
        }),
    ],
    [
      "post-tool",
      (forwarder: TurnForwarder) =>
        forwarder.observePostTool({
          toolName: "read_file",
          toolCallId: "c1",
          succeeded: true,
        }),
    ],
    [
      "host-tool",
      (forwarder: TurnForwarder) =>
        forwarder.invokeHostTool({
          toolName: "verify_complete_task",
          toolCallId: "c1",
          argumentsJson: "{}",
        }),
    ],
  ])(
    "aborts %s RPC during an async frame write without unhandled rejection",
    async (_label, begin) => {
      let writeStarted!: () => void;
      const started = new Promise<void>((resolve) => {
        writeStarted = resolve;
      });
      let releaseWrite!: () => void;
      const gate = new Promise<void>((resolve) => {
        releaseWrite = resolve;
      });
      const outbound = new PipeChannel<Frame>();
      const forwarder = new TurnForwarder({
        writer: async (frame) => {
          writeStarted();
          await gate;
          await outbound.push(frame);
        },
        preFlushHook: async () => {},
      });
      const unhandled: unknown[] = [];
      const onUnhandled = (reason: unknown) => {
        unhandled.push(reason);
      };
      process.on("unhandledRejection", onUnhandled);
      try {
        const observed = begin(forwarder).then(
          () => "resolved",
          (err: unknown) => err,
        );
        await started;
        forwarder.abortPending(new TurnAbortedError());
        await new Promise((resolve) => setTimeout(resolve, 10));
        expect(unhandled).toEqual([]);
        releaseWrite();
        const outcome = await observed;
        expect(outcome).toBeInstanceOf(TurnAbortedError);
        await flushPending();
        expect(unhandled).toEqual([]);
      } finally {
        process.removeListener("unhandledRejection", onUnhandled);
        releaseWrite();
      }
    },
  );

  it("completes host tool response correlation using toolCallId", async () => {
    const { forwarder, inbound, outbound } = makeHost();
    const promise = forwarder.invokeHostTool({
      toolName: "verify_complete_task",
      toolCallId: "call-9",
      argumentsJson: "{}",
      namespace: "nib_verify",
    });
    await flushPending();
    const frame = outbound.drain().find((f) => f.invokeHostTool);
    expect(frame?.invokeHostTool.toolName).toBe("mcp__nib_verify__verify_complete_task");
    await forwarder.handleHostFrame({
      invokeHostToolResponse: {
        toolCallId: "call-9",
        resultType: 1,
        textResultForLlm: "ok",
        handlerError: "",
      },
    });
    const result = await promise;
    expect(result.textResultForLlm).toBe("ok");
  });
});

describe("echo-harness reference plugin", () => {
  it("declares dynamic capabilities and rejects fork with category 8 / 422", async () => {
    const impl = createEchoHarness();
    const caps = (await impl.GetCapabilities({})) as any;
    expect(caps.harnessName).toBe("echo-harness");
    expect(caps.protocolVersion).toBe(2);
    expect(caps.builtinTools.map((t: any) => t.name)).toContain("run_shell");
    const fork = (await impl.OpenSession({
      sessionId: "s1",
      forkFromSessionId: "source",
    })) as any;
    expect(fork.error?.category).toBe(8);
    expect(fork.error?.httpStatusCode).toBe(422);
  });
});
