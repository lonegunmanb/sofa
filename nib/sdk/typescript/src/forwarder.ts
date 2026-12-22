import { randomUUID } from "node:crypto";
import {
  DefaultHostToolNamespace,
  qualifyHostToolName,
  ToolCategory,
} from "./manifest";
import { scrubSessionEvent } from "./scrub";
import type { SecretScrubber, SessionEventRecord } from "./scrub";

export class PipeChannel<T> {
  private items: T[] = [];
  private waiters: Array<(value: T | undefined) => void> = [];
  private closed = false;

  push(item: T): void {
    if (this.closed) {
      throw new Error("PipeChannel is closed");
    }
    const waiter = this.waiters.shift();
    if (waiter) {
      waiter(item);
      return;
    }
    this.items.push(item);
  }

  get length(): number {
    return this.items.length;
  }

  async read(): Promise<T | undefined> {
    if (this.items.length > 0) {
      return this.items.shift() as T;
    }
    if (this.closed) {
      return undefined;
    }
    return new Promise<T | undefined>((resolve) => {
      this.waiters.push(resolve);
    });
  }

  drain(): T[] {
    const drained = this.items;
    this.items = [];
    return drained;
  }

  close(): void {
    this.closed = true;
    const waiters = this.waiters.splice(0);
    for (const waiter of waiters) {
      waiter(undefined);
    }
  }
}

export class TurnAbortedError extends Error {
  constructor(message = "turn aborted") {
    super(message);
    this.name = "TurnAbortedError";
  }
}

export interface ForwarderFrame {
  event?: Record<string, unknown>;
  preToolUse?: Record<string, unknown>;
  postToolUse?: Record<string, unknown>;
  invokeHostTool?: Record<string, unknown>;
  turnResult?: Record<string, unknown>;
  flushAck?: { flushId: string };
  [key: string]: unknown;
}

export interface TurnForwarderOptions {
  writer: (frame: ForwarderFrame) => void | Promise<void>;
  preFlushHook?: () => void | Promise<void>;
  hostToolNamespace?: string;
  generateHookCallId?: () => string;
  onStartTurn?: (request: Record<string, unknown>) => void | Promise<void>;
  onError?: (err: unknown) => void;
  scrubber?: SecretScrubber;
  maxFieldBytes?: number;
}

export interface PreToolObservationInput {
  toolCallId?: string;
  toolName: string;
  argumentsJson?: Buffer | Uint8Array | string | Record<string, unknown>;
  toolCategory?: number | ToolCategory;
  commandPreview?: string;
  channel?: number;
  subagentId?: string;
}

export interface PreToolObservationResult {
  hookCallId: string;
  allow: boolean;
  denyReason: string;
  modifiedArgumentsJson?: Buffer;
  additionalContext: string;
}

export interface PostToolObservationInput {
  toolCallId?: string;
  toolName: string;
  succeeded: boolean;
  errorMessage?: string;
  commandPreview?: string;
  exitCode?: number;
  hasExitCode?: boolean;
  channel?: number;
  subagentId?: string;
  argumentsJson?: Buffer | Uint8Array | string | Record<string, unknown>;
}

export interface PostToolObservationResult {
  hookCallId: string;
  additionalContext: string;
}

export interface InvokeHostToolInput {
  toolCallId?: string;
  toolName: string;
  argumentsJson?: Buffer | Uint8Array | string | Record<string, unknown>;
  namespace?: string;
}

export interface InvokeHostToolResult {
  toolCallId: string;
  resultType: number;
  textResultForLlm: string;
  handlerError: string;
}

interface Pending<T> {
  resolve: (value: T) => void;
  reject: (reason: unknown) => void;
}

interface QueuedFrame {
  frame: ForwarderFrame;
  resolve: () => void;
  reject: (reason: unknown) => void;
}

function toBytes(
  value: Buffer | Uint8Array | string | Record<string, unknown> | undefined,
): Buffer {
  if (value === undefined) {
    return Buffer.alloc(0);
  }
  if (Buffer.isBuffer(value)) {
    return value;
  }
  if (value instanceof Uint8Array) {
    return Buffer.from(value);
  }
  if (typeof value === "string") {
    return Buffer.from(value);
  }
  return Buffer.from(JSON.stringify(value));
}

export class TurnForwarder {
  private readonly channel = new PipeChannel<QueuedFrame>();
  private readonly writer: (frame: ForwarderFrame) => void | Promise<void>;
  private readonly preFlushHook?: () => void | Promise<void>;
  private readonly generateHookCallId: () => string;
  private onStartTurn?: (request: Record<string, unknown>) => void | Promise<void>;
  private readonly onError?: (err: unknown) => void;
  private hostToolNamespace: string;
  private scrubber?: SecretScrubber;
  private maxFieldBytes = 0;
  private pendingCount = 0;
  private drainWaiters: Array<() => void> = [];
  private closed = false;
  private writeError: unknown = undefined;
  private readonly preToolWaiters = new Map<string, Array<Pending<Record<string, unknown>>>>();
  private readonly postToolWaiters = new Map<string, Array<Pending<Record<string, unknown>>>>();
  private readonly hostToolWaiters = new Map<string, Array<Pending<Record<string, unknown>>>>();
  private readonly pump: Promise<void>;

  constructor(options: TurnForwarderOptions) {
    this.writer = options.writer;
    this.preFlushHook = options.preFlushHook;
    this.hostToolNamespace = options.hostToolNamespace ?? DefaultHostToolNamespace;
    this.generateHookCallId =
      options.generateHookCallId ?? (() => `hook-${randomUUID()}`);
    this.onStartTurn = options.onStartTurn;
    this.onError = options.onError;
    this.scrubber = options.scrubber;
    this.maxFieldBytes = options.maxFieldBytes ?? 0;
    this.pump = this.runPump();
  }

  setHostToolNamespace(namespace?: string): void {
    this.hostToolNamespace = namespace ?? DefaultHostToolNamespace;
  }

  setEventScrubber(scrubber?: SecretScrubber, maxFieldBytes = 0): void {
    this.scrubber = scrubber;
    this.maxFieldBytes = maxFieldBytes;
  }

  setStartTurnHandler(handler: (request: Record<string, unknown>) => void | Promise<void>): void {
    this.onStartTurn = handler;
  }

  private async runPump(): Promise<void> {
    for (;;) {
      const item = await this.channel.read();
      if (!item) {
        return;
      }
      try {
        await this.writer(item.frame);
        item.resolve();
      } catch (err) {
        this.writeError = this.writeError ?? err;
        item.reject(err);
      } finally {
        this.pendingCount -= 1;
        if (this.pendingCount === 0) {
          this.notifyDrainWaiters();
        }
      }
    }
  }

  private notifyDrainWaiters(): void {
    const waiters = this.drainWaiters.splice(0);
    for (const waiter of waiters) {
      waiter();
    }
  }

  private enqueue(frame: ForwarderFrame): Promise<void> {
    if (this.closed) {
      return Promise.reject(new Error("TurnForwarder is closed"));
    }
    if (this.scrubber && frame.event) {
      scrubSessionEvent(
        this.scrubber,
        frame.event as SessionEventRecord,
        this.maxFieldBytes,
      );
    }
    this.pendingCount += 1;
    return new Promise<void>((resolve, reject) => {
      try {
        this.channel.push({ frame, resolve, reject });
      } catch (err) {
        this.pendingCount -= 1;
        reject(err);
      }
    });
  }

  async drain(): Promise<void> {
    if (this.pendingCount > 0) {
      await new Promise<void>((resolve) => {
        this.drainWaiters.push(resolve);
      });
    }
    if (this.writeError !== undefined) {
      throw this.writeError;
    }
  }

  async close(): Promise<void> {
    if (this.closed) {
      return;
    }
    this.closed = true;
    this.channel.close();
    const queued = this.channel.drain();
    if (queued.length > 0) {
      const closedError = new TurnAbortedError("forwarder closed");
      for (const item of queued) {
        item.reject(closedError);
        this.pendingCount -= 1;
      }
      if (this.pendingCount === 0) {
        this.notifyDrainWaiters();
      }
    }
    this.rejectAllPending(new TurnAbortedError("forwarder closed"));
    await this.pump.catch(() => undefined);
  }

  private addPending<T>(
    map: Map<string, Array<Pending<T>>>,
    key: string,
  ): Promise<T> {
    const promise = new Promise<T>((resolve, reject) => {
      const list = map.get(key) ?? [];
      list.push({ resolve, reject });
      map.set(key, list);
    });
    // Observation is attached immediately so abort/close during an async write
    // cannot surface as an unhandled rejection; callers still observe the
    // rejection when they await the returned promise.
    promise.catch(() => undefined);
    return promise;
  }

  private reportError(err: unknown): void {
    try {
      this.onError?.(err);
    } catch {
      // error reporting must never mask the original failure
    }
  }

  private deliver<T>(map: Map<string, Array<Pending<T>>>, key: string, value: T): void {
    const list = map.get(key);
    if (!list || list.length === 0) {
      return;
    }
    const pending = list.shift() as Pending<T>;
    if (list.length === 0) {
      map.delete(key);
    }
    pending.resolve(value);
  }

  private rejectAllPending(error: unknown): void {
    for (const map of [this.preToolWaiters, this.postToolWaiters, this.hostToolWaiters]) {
      for (const list of map.values()) {
        for (const pending of list) {
          pending.reject(error);
        }
      }
      map.clear();
    }
  }

  abortPending(error: unknown = new TurnAbortedError()): void {
    this.rejectAllPending(error);
  }

  emitEvent(event: Record<string, unknown>): Promise<void> {
    const payload: Record<string, unknown> = {
      eventId: randomUUID(),
      timestampUnixNano: (BigInt(Date.now()) * 1_000_000n).toString(),
      ...event,
    };
    return this.enqueue({ event: payload });
  }

  emitModelStepStarted(input: { messageId?: string; text?: string } = {}): Promise<void> {
    return this.emitEvent({
      kind: 18,
      messageId: input.messageId ?? `msg-${randomUUID()}`,
      text: input.text ?? "",
    });
  }

  async observePreTool(input: PreToolObservationInput): Promise<PreToolObservationResult> {
    const hookCallId = this.generateHookCallId();
    const toolCallId = input.toolCallId ?? "";
    const pending = this.addPending(this.preToolWaiters, hookCallId);
    try {
      await this.enqueue({
        preToolUse: {
          hookCallId,
          toolCallId,
          toolName: input.toolName,
          argumentsJson: toBytes(input.argumentsJson),
          toolCategory: input.toolCategory ?? ToolCategory.Unspecified,
          commandPreview: input.commandPreview ?? "",
          channel: input.channel ?? 0,
          subagentId: input.subagentId ?? "",
        },
      });
    } catch (err) {
      this.deliver(this.preToolWaiters, hookCallId, {
        hookCallId,
        allow: false,
        denyReason: String(err),
      });
      throw err;
    }
    const decision = await pending;
    const modified =
      decision.modifiedArgumentsJson instanceof Uint8Array
        ? Buffer.from(decision.modifiedArgumentsJson)
        : undefined;
    return {
      hookCallId,
      allow: Boolean(decision.allow),
      denyReason: typeof decision.denyReason === "string" ? decision.denyReason : "",
      modifiedArgumentsJson: modified && modified.length > 0 ? modified : undefined,
      additionalContext:
        typeof decision.additionalContext === "string" ? decision.additionalContext : "",
    };
  }

  async observePostTool(input: PostToolObservationInput): Promise<PostToolObservationResult> {
    const hookCallId = this.generateHookCallId();
    const toolCallId = input.toolCallId ?? "";
    const pending = this.addPending(this.postToolWaiters, hookCallId);
    try {
      await this.enqueue({
        postToolUse: {
          hookCallId,
          toolCallId,
          toolName: input.toolName,
          succeeded: Boolean(input.succeeded),
          errorMessage: input.errorMessage ?? "",
          commandPreview: input.commandPreview ?? "",
          exitCode: input.exitCode ?? 0,
          hasExitCode: Boolean(input.hasExitCode),
          channel: input.channel ?? 0,
          subagentId: input.subagentId ?? "",
          argumentsJson: toBytes(input.argumentsJson),
        },
      });
    } catch (err) {
      this.deliver(this.postToolWaiters, hookCallId, {
        hookCallId,
        additionalContext: "",
      });
      throw err;
    }
    const ack = await pending;
    return {
      hookCallId,
      additionalContext:
        typeof ack.additionalContext === "string" ? ack.additionalContext : "",
    };
  }

  async invokeHostTool(input: InvokeHostToolInput): Promise<InvokeHostToolResult> {
    const toolCallId = input.toolCallId ?? "";
    const namespace = input.namespace ?? this.hostToolNamespace;
    const toolName = qualifyHostToolName(input.toolName, namespace);
    const pending = this.addPending(this.hostToolWaiters, toolCallId);
    try {
      await this.enqueue({
        invokeHostTool: {
          toolCallId,
          toolName,
          argumentsJson: toBytes(input.argumentsJson),
        },
      });
    } catch (err) {
      this.deliver(this.hostToolWaiters, toolCallId, {
        toolCallId,
        resultType: 2,
        textResultForLlm: "",
        handlerError: String(err),
      });
      throw err;
    }
    const response = await pending;
    return {
      toolCallId:
        typeof response.toolCallId === "string" ? response.toolCallId : toolCallId,
      resultType: typeof response.resultType === "number" ? response.resultType : 0,
      textResultForLlm:
        typeof response.textResultForLlm === "string" ? response.textResultForLlm : "",
      handlerError:
        typeof response.handlerError === "string" ? response.handlerError : "",
    };
  }

  finishTurn(result: {
    turnId: string;
    assistantMessageId?: string;
    finalContent?: string;
    error?: { category: number; httpStatusCode?: number; message: string };
  }): Promise<void> {
    const turnResult: Record<string, unknown> = {
      turnId: result.turnId,
      assistantMessageId: result.assistantMessageId ?? "",
      finalContent: result.finalContent ?? "",
    };
    if (result.error) {
      turnResult.error = {
        category: result.error.category,
        httpStatusCode: result.error.httpStatusCode ?? 0,
        message: result.error.message,
      };
    }
    return this.enqueue({ turnResult });
  }

  private async handleFlush(request: { flushId?: string }): Promise<void> {
    try {
      if (this.preFlushHook) {
        await this.preFlushHook();
      }
      await this.drain();
    } catch (err) {
      this.reportError(err);
      throw err;
    }
    await this.enqueue({ flushAck: { flushId: request.flushId ?? "" } });
  }

  async handleHostFrame(frame: Record<string, unknown> | undefined | null): Promise<void> {
    if (!frame || typeof frame !== "object") {
      return;
    }
    const flushRequest = frame.flushRequest as { flushId?: string } | undefined;
    if (flushRequest) {
      await this.handleFlush(flushRequest);
      return;
    }
    const startTurn = frame.startTurn as Record<string, unknown> | undefined;
    if (startTurn) {
      if (this.onStartTurn) {
        await this.onStartTurn(startTurn);
      }
      return;
    }
    const preDecision = frame.preToolUseDecision as
      | (Record<string, unknown> & { hookCallId?: string })
      | undefined;
    if (preDecision) {
      this.deliver(this.preToolWaiters, preDecision.hookCallId ?? "", preDecision);
      return;
    }
    const postAck = frame.postToolUseAck as
      | (Record<string, unknown> & { hookCallId?: string })
      | undefined;
    if (postAck) {
      this.deliver(this.postToolWaiters, postAck.hookCallId ?? "", postAck);
      return;
    }
    const hostResponse = frame.invokeHostToolResponse as
      | (Record<string, unknown> & { toolCallId?: string })
      | undefined;
    if (hostResponse) {
      this.deliver(this.hostToolWaiters, hostResponse.toolCallId ?? "", hostResponse);
    }
  }
}
