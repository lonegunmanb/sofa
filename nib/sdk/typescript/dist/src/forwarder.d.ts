import { ToolCategory } from "./manifest";
export declare class PipeChannel<T> {
    private items;
    private waiters;
    private closed;
    push(item: T): void;
    get length(): number;
    read(): Promise<T | undefined>;
    drain(): T[];
    close(): void;
}
export declare class TurnAbortedError extends Error {
    constructor(message?: string);
}
export interface ForwarderFrame {
    event?: Record<string, unknown>;
    preToolUse?: Record<string, unknown>;
    postToolUse?: Record<string, unknown>;
    invokeHostTool?: Record<string, unknown>;
    turnResult?: Record<string, unknown>;
    flushAck?: {
        flushId: string;
    };
    [key: string]: unknown;
}
export interface TurnForwarderOptions {
    writer: (frame: ForwarderFrame) => void | Promise<void>;
    preFlushHook?: () => void | Promise<void>;
    hostToolNamespace?: string;
    generateHookCallId?: () => string;
    onStartTurn?: (request: Record<string, unknown>) => void | Promise<void>;
    onError?: (err: unknown) => void;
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
export declare class TurnForwarder {
    private readonly channel;
    private readonly writer;
    private readonly preFlushHook?;
    private readonly generateHookCallId;
    private onStartTurn?;
    private readonly onError?;
    private hostToolNamespace;
    private pendingCount;
    private drainWaiters;
    private closed;
    private writeError;
    private readonly preToolWaiters;
    private readonly postToolWaiters;
    private readonly hostToolWaiters;
    private readonly pump;
    constructor(options: TurnForwarderOptions);
    setHostToolNamespace(namespace?: string): void;
    setStartTurnHandler(handler: (request: Record<string, unknown>) => void | Promise<void>): void;
    private runPump;
    private notifyDrainWaiters;
    private enqueue;
    drain(): Promise<void>;
    close(): Promise<void>;
    private addPending;
    private reportError;
    private deliver;
    private rejectAllPending;
    abortPending(error?: unknown): void;
    emitEvent(event: Record<string, unknown>): Promise<void>;
    emitModelStepStarted(input?: {
        messageId?: string;
        text?: string;
    }): Promise<void>;
    observePreTool(input: PreToolObservationInput): Promise<PreToolObservationResult>;
    observePostTool(input: PostToolObservationInput): Promise<PostToolObservationResult>;
    invokeHostTool(input: InvokeHostToolInput): Promise<InvokeHostToolResult>;
    finishTurn(result: {
        turnId: string;
        assistantMessageId?: string;
        finalContent?: string;
        error?: {
            category: number;
            httpStatusCode?: number;
            message: string;
        };
    }): Promise<void>;
    private handleFlush;
    handleHostFrame(frame: Record<string, unknown> | undefined | null): Promise<void>;
}
