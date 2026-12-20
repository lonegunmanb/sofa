"use strict";
Object.defineProperty(exports, "__esModule", { value: true });
exports.TurnForwarder = exports.TurnAbortedError = exports.PipeChannel = void 0;
const node_crypto_1 = require("node:crypto");
const manifest_1 = require("./manifest");
class PipeChannel {
    items = [];
    waiters = [];
    closed = false;
    push(item) {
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
    get length() {
        return this.items.length;
    }
    async read() {
        if (this.items.length > 0) {
            return this.items.shift();
        }
        if (this.closed) {
            return undefined;
        }
        return new Promise((resolve) => {
            this.waiters.push(resolve);
        });
    }
    drain() {
        const drained = this.items;
        this.items = [];
        return drained;
    }
    close() {
        this.closed = true;
        const waiters = this.waiters.splice(0);
        for (const waiter of waiters) {
            waiter(undefined);
        }
    }
}
exports.PipeChannel = PipeChannel;
class TurnAbortedError extends Error {
    constructor(message = "turn aborted") {
        super(message);
        this.name = "TurnAbortedError";
    }
}
exports.TurnAbortedError = TurnAbortedError;
function toBytes(value) {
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
class TurnForwarder {
    channel = new PipeChannel();
    writer;
    preFlushHook;
    generateHookCallId;
    onStartTurn;
    onError;
    hostToolNamespace;
    pendingCount = 0;
    drainWaiters = [];
    closed = false;
    writeError = undefined;
    preToolWaiters = new Map();
    postToolWaiters = new Map();
    hostToolWaiters = new Map();
    pump;
    constructor(options) {
        this.writer = options.writer;
        this.preFlushHook = options.preFlushHook;
        this.hostToolNamespace = options.hostToolNamespace ?? manifest_1.DefaultHostToolNamespace;
        this.generateHookCallId =
            options.generateHookCallId ?? (() => `hook-${(0, node_crypto_1.randomUUID)()}`);
        this.onStartTurn = options.onStartTurn;
        this.onError = options.onError;
        this.pump = this.runPump();
    }
    setHostToolNamespace(namespace) {
        this.hostToolNamespace = namespace ?? manifest_1.DefaultHostToolNamespace;
    }
    setStartTurnHandler(handler) {
        this.onStartTurn = handler;
    }
    async runPump() {
        for (;;) {
            const item = await this.channel.read();
            if (!item) {
                return;
            }
            try {
                await this.writer(item.frame);
                item.resolve();
            }
            catch (err) {
                this.writeError = this.writeError ?? err;
                item.reject(err);
            }
            finally {
                this.pendingCount -= 1;
                if (this.pendingCount === 0) {
                    this.notifyDrainWaiters();
                }
            }
        }
    }
    notifyDrainWaiters() {
        const waiters = this.drainWaiters.splice(0);
        for (const waiter of waiters) {
            waiter();
        }
    }
    enqueue(frame) {
        if (this.closed) {
            return Promise.reject(new Error("TurnForwarder is closed"));
        }
        this.pendingCount += 1;
        return new Promise((resolve, reject) => {
            try {
                this.channel.push({ frame, resolve, reject });
            }
            catch (err) {
                this.pendingCount -= 1;
                reject(err);
            }
        });
    }
    async drain() {
        if (this.pendingCount > 0) {
            await new Promise((resolve) => {
                this.drainWaiters.push(resolve);
            });
        }
        if (this.writeError !== undefined) {
            throw this.writeError;
        }
    }
    async close() {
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
    addPending(map, key) {
        const promise = new Promise((resolve, reject) => {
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
    reportError(err) {
        try {
            this.onError?.(err);
        }
        catch {
            // error reporting must never mask the original failure
        }
    }
    deliver(map, key, value) {
        const list = map.get(key);
        if (!list || list.length === 0) {
            return;
        }
        const pending = list.shift();
        if (list.length === 0) {
            map.delete(key);
        }
        pending.resolve(value);
    }
    rejectAllPending(error) {
        for (const map of [this.preToolWaiters, this.postToolWaiters, this.hostToolWaiters]) {
            for (const list of map.values()) {
                for (const pending of list) {
                    pending.reject(error);
                }
            }
            map.clear();
        }
    }
    abortPending(error = new TurnAbortedError()) {
        this.rejectAllPending(error);
    }
    emitEvent(event) {
        const payload = {
            eventId: (0, node_crypto_1.randomUUID)(),
            timestampUnixNano: (BigInt(Date.now()) * 1000000n).toString(),
            ...event,
        };
        return this.enqueue({ event: payload });
    }
    emitModelStepStarted(input = {}) {
        return this.emitEvent({
            kind: 18,
            messageId: input.messageId ?? `msg-${(0, node_crypto_1.randomUUID)()}`,
            text: input.text ?? "",
        });
    }
    async observePreTool(input) {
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
                    toolCategory: input.toolCategory ?? manifest_1.ToolCategory.Unspecified,
                    commandPreview: input.commandPreview ?? "",
                    channel: input.channel ?? 0,
                    subagentId: input.subagentId ?? "",
                },
            });
        }
        catch (err) {
            this.deliver(this.preToolWaiters, hookCallId, {
                hookCallId,
                allow: false,
                denyReason: String(err),
            });
            throw err;
        }
        const decision = await pending;
        const modified = decision.modifiedArgumentsJson instanceof Uint8Array
            ? Buffer.from(decision.modifiedArgumentsJson)
            : undefined;
        return {
            hookCallId,
            allow: Boolean(decision.allow),
            denyReason: typeof decision.denyReason === "string" ? decision.denyReason : "",
            modifiedArgumentsJson: modified && modified.length > 0 ? modified : undefined,
            additionalContext: typeof decision.additionalContext === "string" ? decision.additionalContext : "",
        };
    }
    async observePostTool(input) {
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
        }
        catch (err) {
            this.deliver(this.postToolWaiters, hookCallId, {
                hookCallId,
                additionalContext: "",
            });
            throw err;
        }
        const ack = await pending;
        return {
            hookCallId,
            additionalContext: typeof ack.additionalContext === "string" ? ack.additionalContext : "",
        };
    }
    async invokeHostTool(input) {
        const toolCallId = input.toolCallId ?? "";
        const namespace = input.namespace ?? this.hostToolNamespace;
        const toolName = (0, manifest_1.qualifyHostToolName)(input.toolName, namespace);
        const pending = this.addPending(this.hostToolWaiters, toolCallId);
        try {
            await this.enqueue({
                invokeHostTool: {
                    toolCallId,
                    toolName,
                    argumentsJson: toBytes(input.argumentsJson),
                },
            });
        }
        catch (err) {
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
            toolCallId: typeof response.toolCallId === "string" ? response.toolCallId : toolCallId,
            resultType: typeof response.resultType === "number" ? response.resultType : 0,
            textResultForLlm: typeof response.textResultForLlm === "string" ? response.textResultForLlm : "",
            handlerError: typeof response.handlerError === "string" ? response.handlerError : "",
        };
    }
    finishTurn(result) {
        const turnResult = {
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
    async handleFlush(request) {
        try {
            if (this.preFlushHook) {
                await this.preFlushHook();
            }
            await this.drain();
        }
        catch (err) {
            this.reportError(err);
            throw err;
        }
        await this.enqueue({ flushAck: { flushId: request.flushId ?? "" } });
    }
    async handleHostFrame(frame) {
        if (!frame || typeof frame !== "object") {
            return;
        }
        const flushRequest = frame.flushRequest;
        if (flushRequest) {
            await this.handleFlush(flushRequest);
            return;
        }
        const startTurn = frame.startTurn;
        if (startTurn) {
            if (this.onStartTurn) {
                await this.onStartTurn(startTurn);
            }
            return;
        }
        const preDecision = frame.preToolUseDecision;
        if (preDecision) {
            this.deliver(this.preToolWaiters, preDecision.hookCallId ?? "", preDecision);
            return;
        }
        const postAck = frame.postToolUseAck;
        if (postAck) {
            this.deliver(this.postToolWaiters, postAck.hookCallId ?? "", postAck);
            return;
        }
        const hostResponse = frame.invokeHostToolResponse;
        if (hostResponse) {
            this.deliver(this.hostToolWaiters, hostResponse.toolCallId ?? "", hostResponse);
        }
    }
}
exports.TurnForwarder = TurnForwarder;
