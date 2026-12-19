"use strict";
var __createBinding = (this && this.__createBinding) || (Object.create ? (function(o, m, k, k2) {
    if (k2 === undefined) k2 = k;
    var desc = Object.getOwnPropertyDescriptor(m, k);
    if (!desc || ("get" in desc ? !m.__esModule : desc.writable || desc.configurable)) {
      desc = { enumerable: true, get: function() { return m[k]; } };
    }
    Object.defineProperty(o, k2, desc);
}) : (function(o, m, k, k2) {
    if (k2 === undefined) k2 = k;
    o[k2] = m[k];
}));
var __setModuleDefault = (this && this.__setModuleDefault) || (Object.create ? (function(o, v) {
    Object.defineProperty(o, "default", { enumerable: true, value: v });
}) : function(o, v) {
    o["default"] = v;
});
var __importStar = (this && this.__importStar) || (function () {
    var ownKeys = function(o) {
        ownKeys = Object.getOwnPropertyNames || function (o) {
            var ar = [];
            for (var k in o) if (Object.prototype.hasOwnProperty.call(o, k)) ar[ar.length] = k;
            return ar;
        };
        return ownKeys(o);
    };
    return function (mod) {
        if (mod && mod.__esModule) return mod;
        var result = {};
        if (mod != null) for (var k = ownKeys(mod), i = 0; i < k.length; i++) if (k[i] !== "default") __createBinding(result, mod, k[i]);
        __setModuleDefault(result, mod);
        return result;
    };
})();
Object.defineProperty(exports, "__esModule", { value: true });
exports.ProviderStreamError = void 0;
exports.createEchoHarness = createEchoHarness;
exports.main = main;
const fs = __importStar(require("node:fs"));
const path = __importStar(require("node:path"));
const node_child_process_1 = require("node:child_process");
const node_crypto_1 = require("node:crypto");
const src_1 = require("../src");
const BUILTIN_TOOL_META = [
    {
        name: "read_file",
        description: "Read a UTF-8 text file from the workspace.",
        category: src_1.ToolCategory.Read,
        pathArgKeys: ["path"],
        expectsStreamStart: false,
        parameters: {
            type: "object",
            properties: { path: { type: "string", description: "File path to read" } },
            required: ["path"],
        },
    },
    {
        name: "write_file",
        description: "Write a UTF-8 text file into the workspace.",
        category: src_1.ToolCategory.Write,
        pathArgKeys: ["path"],
        expectsStreamStart: false,
        parameters: {
            type: "object",
            properties: {
                path: { type: "string", description: "File path to write" },
                content: { type: "string", description: "File content" },
            },
            required: ["path", "content"],
        },
    },
    {
        name: "run_shell",
        description: "Run a shell command in the workspace.",
        category: src_1.ToolCategory.Exec,
        pathArgKeys: [],
        expectsStreamStart: true,
        parameters: {
            type: "object",
            properties: { command: { type: "string", description: "Shell command" } },
            required: ["command"],
        },
    },
];
const BUILTIN_BY_NAME = new Map(BUILTIN_TOOL_META.map((tool) => [tool.name, tool]));
const sessions = new Map();
const activeTurns = new Map();
function str(value) {
    return typeof value === "string" ? value : "";
}
function isRecord(value) {
    return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}
function errorMessage(err) {
    return err instanceof Error ? err.message : String(err);
}
class ProviderStreamError extends Error {
    code;
    constructor(code, message) {
        super(message);
        this.code = code;
        this.name = "ProviderStreamError";
    }
}
exports.ProviderStreamError = ProviderStreamError;
function killProcessTree(child) {
    const pid = child.pid;
    if (!pid) {
        try {
            child.kill("SIGKILL");
        }
        catch {
            // process already exited
        }
        return;
    }
    if (process.platform === "win32") {
        try {
            (0, node_child_process_1.spawnSync)("taskkill", ["/pid", String(pid), "/T", "/F"], { stdio: "ignore" });
        }
        catch {
            // taskkill unavailable; fall back to the direct child
        }
        try {
            child.kill("SIGKILL");
        }
        catch {
            // process already exited
        }
        return;
    }
    try {
        process.kill(-pid, "SIGKILL");
        return;
    }
    catch {
        // process group already gone or not a group leader
    }
    try {
        child.kill("SIGKILL");
    }
    catch {
        // process already exited
    }
}
function ensureNotAborted(turn) {
    if (!turn.aborted) {
        return;
    }
    if (turn.abortError instanceof Error) {
        throw turn.abortError;
    }
    throw new src_1.TurnAbortedError();
}
function normalizeProvider(raw) {
    const value = isRecord(raw) ? raw : {};
    const headers = {};
    if (isRecord(value.headers)) {
        for (const [key, headerValue] of Object.entries(value.headers)) {
            if (typeof headerValue === "string") {
                headers[key] = headerValue;
            }
        }
    }
    return {
        type: str(value.type),
        baseUrl: str(value.baseUrl),
        wireApi: str(value.wireApi),
        modelId: str(value.modelId),
        wireModel: str(value.wireModel),
        apiKey: str(value.apiKey),
        bearerToken: str(value.bearerToken),
        headers,
    };
}
function normalizeHostTools(raw, namespace) {
    if (!Array.isArray(raw)) {
        return [];
    }
    const tools = [];
    for (const entry of raw) {
        if (!isRecord(entry)) {
            continue;
        }
        const rawName = str(entry.name).trim();
        if (rawName === "") {
            continue;
        }
        const name = (0, src_1.restoreHostToolName)(rawName, namespace);
        let parameters = { type: "object", properties: {} };
        if (entry.parametersJsonSchema instanceof Uint8Array) {
            const text = Buffer.from(entry.parametersJsonSchema).toString("utf8").trim();
            if (text !== "") {
                try {
                    const parsed = JSON.parse(text);
                    if (isRecord(parsed)) {
                        parameters = parsed;
                    }
                }
                catch {
                    // fall back to an unconstrained object schema
                }
            }
        }
        tools.push({ name, description: str(entry.description), parameters });
    }
    return tools;
}
function createActiveTurn(sessionId, turnId, forwarder) {
    const turn = {
        sessionId,
        turnId,
        aborted: false,
        abortController: new AbortController(),
        children: new Set(),
        childExits: new Set(),
        forwarder,
        abort: (reason) => {
            if (turn.aborted) {
                return;
            }
            turn.aborted = true;
            turn.abortError = reason ?? new src_1.TurnAbortedError();
            turn.abortController.abort();
            for (const child of turn.children) {
                killProcessTree(child);
            }
            turn.children.clear();
            turn.forwarder?.abortPending(turn.abortError);
        },
    };
    return turn;
}
function toolDefinitions(session) {
    const definitions = BUILTIN_TOOL_META.map((tool) => ({
        name: tool.name,
        description: tool.description,
        parameters: tool.parameters,
    }));
    for (const hostTool of session.hostTools) {
        definitions.push({
            name: (0, src_1.qualifyHostToolName)(hostTool.name, session.hostToolNamespace),
            description: hostTool.description,
            parameters: hostTool.parameters,
        });
    }
    return definitions;
}
function joinEndpoint(baseUrl, suffix) {
    const base = baseUrl.replace(/\/+$/, "");
    if (base.endsWith(suffix)) {
        return base;
    }
    if (base.endsWith("/v1")) {
        return `${base}${suffix}`;
    }
    return `${base}/v1${suffix}`;
}
function toChatMessages(session) {
    const messages = [];
    if (session.systemPrompt !== "") {
        messages.push({ role: "system", content: session.systemPrompt });
    }
    for (const message of session.history) {
        if (message.tool_calls && message.tool_calls.length > 0) {
            messages.push({
                role: message.role,
                content: message.content,
                tool_calls: message.tool_calls,
            });
            continue;
        }
        if (message.role === "tool") {
            messages.push({
                role: "tool",
                tool_call_id: message.tool_call_id ?? "",
                content: message.content ?? "",
            });
            continue;
        }
        messages.push({ role: message.role, content: message.content ?? "" });
    }
    return messages;
}
function toResponsesInput(session) {
    const items = [];
    if (session.systemPrompt !== "") {
        items.push({ role: "system", content: session.systemPrompt });
    }
    for (const message of session.history) {
        if (message.tool_calls && message.tool_calls.length > 0) {
            if ((message.content ?? "") !== "") {
                items.push({ role: "assistant", content: message.content });
            }
            for (const call of message.tool_calls) {
                items.push({
                    type: "function_call",
                    call_id: call.id,
                    name: call.function.name,
                    arguments: call.function.arguments,
                });
            }
            continue;
        }
        if (message.role === "tool") {
            items.push({
                type: "function_call_output",
                call_id: message.tool_call_id ?? "",
                output: message.content ?? "",
            });
            continue;
        }
        items.push({ role: message.role, content: message.content ?? "" });
    }
    return items;
}
function createChatBody(session, model) {
    return {
        model,
        stream: true,
        messages: toChatMessages(session),
        tools: toolDefinitions(session).map((tool) => ({
            type: "function",
            function: {
                name: tool.name,
                description: tool.description,
                parameters: tool.parameters,
            },
        })),
    };
}
function createResponsesBody(session, model) {
    return {
        model,
        stream: true,
        input: toResponsesInput(session),
        tools: toolDefinitions(session).map((tool) => ({
            type: "function",
            name: tool.name,
            description: tool.description,
            parameters: tool.parameters,
        })),
    };
}
function extractChatChunk(obj, textRef, toolCalls, usageRef, terminalRef) {
    const usage = obj.usage;
    if (isRecord(usage)) {
        usageRef.value = {
            model: "",
            apiCallId: "",
            inputTokens: Number(usage.prompt_tokens ?? 0),
            outputTokens: Number(usage.completion_tokens ?? 0),
            reasoningTokens: Number((isRecord(usage.completion_tokens_details)
                ? usage.completion_tokens_details.reasoning_tokens
                : 0) ?? 0),
            cacheReadTokens: Number((isRecord(usage.prompt_tokens_details)
                ? usage.prompt_tokens_details.cached_tokens
                : 0) ?? 0),
            cacheWriteTokens: 0,
        };
    }
    const choices = Array.isArray(obj.choices) ? obj.choices : [];
    for (const choice of choices) {
        if (!isRecord(choice)) {
            continue;
        }
        if (typeof choice.finish_reason === "string" && choice.finish_reason !== "") {
            terminalRef.value = true;
        }
        const delta = isRecord(choice.delta) ? choice.delta : isRecord(choice.message) ? choice.message : {};
        if (typeof delta.content === "string") {
            textRef.value += delta.content;
        }
        const rawToolCalls = Array.isArray(delta.tool_calls) ? delta.tool_calls : [];
        for (let i = 0; i < rawToolCalls.length; i += 1) {
            const rawCall = rawToolCalls[i];
            if (!isRecord(rawCall)) {
                continue;
            }
            const index = typeof rawCall.index === "number" ? rawCall.index : i;
            const key = String(index);
            const existing = toolCalls.get(key) ?? { index, id: "", name: "", arguments: "" };
            if (typeof rawCall.id === "string" && rawCall.id !== "") {
                existing.id = rawCall.id;
            }
            const fn = isRecord(rawCall.function) ? rawCall.function : {};
            if (typeof fn.name === "string" && fn.name !== "") {
                existing.name += fn.name;
            }
            if (typeof fn.arguments === "string") {
                existing.arguments += fn.arguments;
            }
            toolCalls.set(key, existing);
        }
    }
}
function extractResponsesEvent(obj, textRef, toolCalls, usageRef, terminalRef) {
    const type = str(obj.type);
    if (type === "response.incomplete") {
        const response = isRecord(obj.response) ? obj.response : {};
        const details = isRecord(response.incomplete_details) ? response.incomplete_details : {};
        const reason = str(details.reason) || str(response.status) || "response incomplete";
        throw new ProviderStreamError("incomplete_response_stream", `provider response incomplete: ${reason}`);
    }
    if (type === "response.completed") {
        terminalRef.value = true;
    }
    if (type === "response.output_text.delta" && typeof obj.delta === "string") {
        textRef.value += obj.delta;
        return;
    }
    if (type === "response.function_call_arguments.delta") {
        const key = str(obj.item_id) || str(obj.call_id) || "0";
        const existing = toolCalls.get(key) ?? {
            index: toolCalls.size,
            id: str(obj.call_id),
            name: "",
            arguments: "",
        };
        existing.arguments += str(obj.delta);
        toolCalls.set(key, existing);
        return;
    }
    if (type === "response.function_call_arguments.done") {
        const key = str(obj.item_id) || str(obj.call_id) || "0";
        const existing = toolCalls.get(key) ?? {
            index: toolCalls.size,
            id: str(obj.call_id),
            name: "",
            arguments: "",
        };
        existing.arguments = str(obj.arguments);
        toolCalls.set(key, existing);
        return;
    }
    if (type === "response.output_item.added" || type === "response.output_item.done") {
        const item = isRecord(obj.item) ? obj.item : {};
        if (str(item.type) === "function_call") {
            const key = str(item.call_id) || str(item.id) || String(toolCalls.size);
            const existing = toolCalls.get(key) ?? {
                index: toolCalls.size,
                id: "",
                name: "",
                arguments: "",
            };
            existing.id = str(item.call_id) || str(item.id) || existing.id;
            existing.name = str(item.name) || existing.name;
            if (typeof item.arguments === "string" && item.arguments !== "") {
                existing.arguments = item.arguments;
            }
            toolCalls.set(key, existing);
        }
        return;
    }
    if (type === "response.completed" && isRecord(obj.response)) {
        const response = obj.response;
        const usage = isRecord(response.usage) ? response.usage : undefined;
        if (usage) {
            usageRef.value = {
                model: str(response.model),
                apiCallId: str(response.id),
                inputTokens: Number(usage.input_tokens ?? 0),
                outputTokens: Number(usage.output_tokens ?? 0),
                reasoningTokens: Number((isRecord(usage.output_tokens_details)
                    ? usage.output_tokens_details.reasoning_tokens
                    : 0) ?? 0),
                cacheReadTokens: Number((isRecord(usage.input_tokens_details)
                    ? usage.input_tokens_details.cached_tokens
                    : 0) ?? 0),
                cacheWriteTokens: 0,
            };
        }
        const output = Array.isArray(response.output) ? response.output : [];
        for (const item of output) {
            if (!isRecord(item)) {
                continue;
            }
            if (str(item.type) === "function_call") {
                const key = str(item.call_id) || str(item.id) || String(toolCalls.size);
                toolCalls.set(key, {
                    index: toolCalls.size,
                    id: str(item.call_id) || str(item.id),
                    name: str(item.name),
                    arguments: str(item.arguments),
                });
            }
        }
    }
}
function nextEventBoundary(buffer) {
    const unix = buffer.indexOf("\n\n");
    const windows = buffer.indexOf("\r\n\r\n");
    if (unix === -1 && windows === -1) {
        return undefined;
    }
    if (unix === -1) {
        return { index: windows, length: 4 };
    }
    if (windows === -1) {
        return { index: unix, length: 2 };
    }
    return unix < windows ? { index: unix, length: 2 } : { index: windows, length: 4 };
}
async function callModel(session, turn) {
    const provider = session.provider;
    const baseUrl = provider.baseUrl.trim();
    if (baseUrl === "") {
        throw new Error("echo-harness requires provider.base_url");
    }
    const wireApi = provider.wireApi.toLowerCase();
    const useResponses = wireApi === "responses" || baseUrl.replace(/\/+$/, "").endsWith("/responses");
    const model = provider.wireModel || provider.modelId || session.model || "echo-model";
    const url = useResponses
        ? joinEndpoint(baseUrl, "/responses")
        : joinEndpoint(baseUrl, "/chat/completions");
    const headers = {
        "content-type": "application/json",
        accept: "text/event-stream",
        connection: "close",
        ...provider.headers,
    };
    if (provider.apiKey !== "") {
        headers.authorization = `Bearer ${provider.apiKey}`;
    }
    else if (provider.bearerToken !== "") {
        headers.authorization = `Bearer ${provider.bearerToken}`;
    }
    const body = useResponses
        ? createResponsesBody(session, model)
        : createChatBody(session, model);
    const response = await fetch(url, {
        method: "POST",
        headers,
        body: JSON.stringify(body),
        signal: turn.abortController.signal,
    });
    if (!response.ok) {
        const detail = await response.text().catch(() => "");
        throw new Error(`provider returned ${response.status}: ${detail}`);
    }
    if (!response.body) {
        throw new Error("provider returned an empty response body");
    }
    const decoder = new TextDecoder();
    const reader = response.body.getReader();
    const textRef = { value: "" };
    const usageRef = {};
    const terminalRef = { value: false };
    const toolCalls = new Map();
    let buffer = "";
    let streamDone = false;
    const consumeBlock = (block) => {
        const dataLines = block
            .split(/\r?\n/)
            .filter((line) => line.startsWith("data:"))
            .map((line) => line.slice(5).trimStart());
        if (dataLines.length === 0) {
            return false;
        }
        const data = dataLines.join("\n").trim();
        if (data === "" || data === "[DONE]") {
            return data === "[DONE]";
        }
        let obj;
        try {
            obj = JSON.parse(data);
        }
        catch {
            return false;
        }
        if (!isRecord(obj)) {
            return false;
        }
        if (isRecord(obj.error)) {
            throw new Error(str(obj.error.message) || JSON.stringify(obj.error));
        }
        if (useResponses) {
            if (str(obj.type) === "response.failed" || str(obj.type) === "error") {
                throw new Error(str(obj.message) || JSON.stringify(obj));
            }
            extractResponsesEvent(obj, textRef, toolCalls, usageRef, terminalRef);
        }
        else {
            extractChatChunk(obj, textRef, toolCalls, usageRef, terminalRef);
        }
        return false;
    };
    try {
        while (!streamDone) {
            const { value, done } = await reader.read();
            if (done) {
                break;
            }
            buffer += decoder.decode(value, { stream: true });
            for (;;) {
                const boundary = nextEventBoundary(buffer);
                if (!boundary) {
                    break;
                }
                const block = buffer.slice(0, boundary.index);
                buffer = buffer.slice(boundary.index + boundary.length);
                if (consumeBlock(block)) {
                    streamDone = true;
                    break;
                }
            }
        }
        if (!streamDone) {
            buffer += decoder.decode();
            if (buffer.trim() !== "") {
                consumeBlock(buffer);
            }
        }
    }
    finally {
        await reader.cancel().catch(() => undefined);
    }
    if (useResponses && !terminalRef.value) {
        throw new ProviderStreamError("incomplete_response_stream", "provider responses stream ended without response.completed");
    }
    if (!useResponses && !terminalRef.value) {
        throw new ProviderStreamError("incomplete_chat_stream", "provider chat stream ended without finish_reason");
    }
    const calls = Array.from(toolCalls.values())
        .sort((a, b) => a.index - b.index)
        .filter((call) => call.name !== "")
        .map((call) => ({ id: call.id, name: call.name, arguments: call.arguments }));
    const usage = usageRef.value;
    if (usage) {
        usage.model = usage.model || model;
    }
    return { text: textRef.value, toolCalls: calls, usage };
}
function parseArguments(raw) {
    if (raw.trim() === "") {
        return {};
    }
    try {
        const parsed = JSON.parse(raw);
        return isRecord(parsed) ? parsed : {};
    }
    catch {
        return {};
    }
}
function resolveWorkspacePath(workingDirectory, target) {
    const base = workingDirectory.trim() === "" ? process.cwd() : workingDirectory;
    return path.resolve(base, target);
}
function asStringArg(args, key) {
    return typeof args[key] === "string" ? args[key] : "";
}
async function runShellCommand(command, session, turn, forwarder, toolCall, messageId) {
    if (command.trim() === "") {
        return { succeeded: false, text: "", errorMessage: "run_shell requires a command" };
    }
    ensureNotAborted(turn);
    const cwd = session.workingDirectory.trim() === "" ? process.cwd() : session.workingDirectory;
    const outputEvents = [];
    let output = "";
    return new Promise((resolve) => {
        let child;
        try {
            child = (0, node_child_process_1.spawn)(command, {
                shell: true,
                cwd,
                env: { ...process.env },
                stdio: ["ignore", "pipe", "pipe"],
                detached: process.platform !== "win32",
            });
        }
        catch (err) {
            resolve({ succeeded: false, text: "", errorMessage: errorMessage(err) });
            return;
        }
        turn.children.add(child);
        const childExit = new Promise((resolveExit) => {
            child.once("close", () => resolveExit());
        });
        turn.childExits.add(childExit);
        let settled = false;
        const finish = (result) => {
            if (settled) {
                return;
            }
            settled = true;
            turn.children.delete(child);
            turn.childExits.delete(childExit);
            void Promise.allSettled(outputEvents).then(() => resolve(result));
        };
        const collect = (chunk) => {
            const text = chunk.toString("utf8");
            output += text;
            outputEvents.push(forwarder
                .emitEvent({
                kind: 9,
                messageId,
                toolCallId: toolCall.id,
                toolName: "run_shell",
                text,
            })
                .catch(() => undefined));
        };
        child.stdout?.on("data", collect);
        child.stderr?.on("data", collect);
        child.on("error", (err) => {
            finish({ succeeded: false, text: output, errorMessage: errorMessage(err) });
        });
        child.on("close", (code, signal) => {
            if (turn.aborted) {
                finish({
                    succeeded: false,
                    text: output,
                    errorMessage: "command aborted",
                    exitCode: code ?? 0,
                    hasExitCode: code !== null,
                });
                return;
            }
            if (code === 0) {
                finish({ succeeded: true, text: output, errorMessage: "", exitCode: 0, hasExitCode: true });
                return;
            }
            finish({
                succeeded: false,
                text: output,
                errorMessage: code === null
                    ? `command terminated by signal ${signal ?? "unknown"}`
                    : `command exited with code ${code}`,
                exitCode: code ?? 0,
                hasExitCode: code !== null,
            });
        });
    });
}
async function executeBuiltinTool(name, args, session, turn, forwarder, toolCall, messageId) {
    ensureNotAborted(turn);
    if (name === "read_file") {
        const target = asStringArg(args, "path");
        if (target === "") {
            return { succeeded: false, text: "", errorMessage: "read_file requires path" };
        }
        try {
            const content = await fs.promises.readFile(resolveWorkspacePath(session.workingDirectory, target), "utf8");
            return { succeeded: true, text: content, errorMessage: "" };
        }
        catch (err) {
            return { succeeded: false, text: "", errorMessage: errorMessage(err) };
        }
    }
    if (name === "write_file") {
        const target = asStringArg(args, "path");
        const content = asStringArg(args, "content");
        if (target === "") {
            return { succeeded: false, text: "", errorMessage: "write_file requires path" };
        }
        try {
            const full = resolveWorkspacePath(session.workingDirectory, target);
            await fs.promises.mkdir(path.dirname(full), { recursive: true });
            await fs.promises.writeFile(full, content, "utf8");
            return { succeeded: true, text: `wrote ${target}`, errorMessage: "" };
        }
        catch (err) {
            return { succeeded: false, text: "", errorMessage: errorMessage(err) };
        }
    }
    if (name === "run_shell") {
        return runShellCommand(asStringArg(args, "command"), session, turn, forwarder, toolCall, messageId);
    }
    return { succeeded: false, text: "", errorMessage: `unknown tool: ${name}` };
}
async function executeToolCall(session, turn, forwarder, toolCall, messageId) {
    const namespace = session.hostToolNamespace;
    const rawName = toolCall.name;
    const argumentsJson = toolCall.arguments.trim() === "" ? Buffer.alloc(0) : Buffer.from(toolCall.arguments, "utf8");
    const builtin = BUILTIN_BY_NAME.get(rawName);
    const declaredHost = !builtin &&
        session.hostTools.some((hostTool) => hostTool.name === rawName ||
            (0, src_1.qualifyHostToolName)(hostTool.name, namespace) === rawName);
    const hostTool = !builtin && ((0, src_1.isHostToolName)(rawName) || (0, src_1.isHostTool)(rawName, namespace) || declaredHost);
    if (hostTool) {
        await forwarder.emitEvent({
            kind: 7,
            messageId,
            toolCallId: toolCall.id,
            toolName: rawName,
            argumentsJson,
        });
        const response = await forwarder.invokeHostTool({
            toolCallId: toolCall.id,
            toolName: rawName,
            argumentsJson,
            namespace,
        });
        const failed = response.resultType === 2 || response.handlerError !== "";
        const resultText = failed
            ? response.handlerError || response.textResultForLlm || "host tool failed"
            : response.textResultForLlm;
        await forwarder.emitEvent({
            kind: 10,
            messageId,
            toolCallId: toolCall.id,
            toolName: rawName,
            resultJson: Buffer.from(JSON.stringify(failed ? { error: resultText } : { result: resultText })),
            errorMessage: failed ? resultText : "",
        });
        return failed ? `Error: ${resultText}` : resultText;
    }
    const commandPreview = rawName === "run_shell" ? asStringArg(parseArguments(toolCall.arguments), "command") : "";
    await forwarder.emitEvent({
        kind: 7,
        messageId,
        toolCallId: toolCall.id,
        toolName: rawName,
        argumentsJson,
        text: commandPreview,
    });
    const decision = await forwarder.observePreTool({
        toolCallId: toolCall.id,
        toolName: rawName,
        argumentsJson,
        toolCategory: builtin?.category ?? src_1.ToolCategory.Unspecified,
        commandPreview,
    });
    ensureNotAborted(turn);
    if (!decision.allow) {
        const reason = decision.denyReason || "denied by host pre-tool policy";
        const fullReason = decision.additionalContext
            ? `${reason}: ${decision.additionalContext}`
            : reason;
        await forwarder.observePostTool({
            toolCallId: toolCall.id,
            toolName: rawName,
            succeeded: false,
            errorMessage: fullReason,
            commandPreview,
            argumentsJson,
        });
        await forwarder.emitEvent({
            kind: 10,
            messageId,
            toolCallId: toolCall.id,
            toolName: rawName,
            resultJson: Buffer.from(JSON.stringify({ error: fullReason })),
            errorMessage: fullReason,
        });
        return `Error: ${fullReason}`;
    }
    let effectiveJson = argumentsJson;
    let args = parseArguments(toolCall.arguments);
    if (decision.modifiedArgumentsJson) {
        effectiveJson = decision.modifiedArgumentsJson;
        args = parseArguments(effectiveJson.toString("utf8"));
    }
    ensureNotAborted(turn);
    const result = await executeBuiltinTool(rawName, args, session, turn, forwarder, toolCall, messageId);
    const postAck = await forwarder.observePostTool({
        toolCallId: toolCall.id,
        toolName: rawName,
        succeeded: result.succeeded,
        errorMessage: result.succeeded ? "" : result.errorMessage,
        commandPreview: rawName === "run_shell" ? asStringArg(args, "command") : commandPreview,
        exitCode: result.exitCode ?? 0,
        hasExitCode: Boolean(result.hasExitCode),
        argumentsJson: effectiveJson,
    });
    await forwarder.emitEvent({
        kind: 10,
        messageId,
        toolCallId: toolCall.id,
        toolName: rawName,
        resultJson: Buffer.from(JSON.stringify(result.succeeded ? { result: result.text } : { error: result.errorMessage })),
        errorMessage: result.succeeded ? "" : result.errorMessage,
    });
    let content = result.succeeded ? result.text : `Error: ${result.errorMessage}`;
    for (const extra of [decision.additionalContext, postAck.additionalContext]) {
        if (extra !== "") {
            content += `\n${extra}`;
        }
    }
    return content;
}
async function runEchoTurn(session, turn, prompt, forwarder) {
    if (prompt !== "") {
        session.history.push({ role: "user", content: prompt });
    }
    const maxSteps = 8;
    for (let step = 0; step < maxSteps; step += 1) {
        if (turn.aborted) {
            throw new src_1.TurnAbortedError();
        }
        const messageId = `msg-${(0, node_crypto_1.randomUUID)()}`;
        await forwarder.emitModelStepStarted({ messageId });
        const response = await callModel(session, turn);
        if (response.usage) {
            await forwarder.emitEvent({
                kind: 5,
                messageId,
                usage: {
                    ...response.usage,
                    inputTokens: String(response.usage.inputTokens),
                    outputTokens: String(response.usage.outputTokens),
                    reasoningTokens: String(response.usage.reasoningTokens),
                    cacheReadTokens: String(response.usage.cacheReadTokens),
                    cacheWriteTokens: String(response.usage.cacheWriteTokens),
                },
            });
        }
        if (response.text !== "") {
            await forwarder.emitEvent({ kind: 2, messageId, text: response.text });
        }
        const assistantMessage = {
            role: "assistant",
            content: response.text === "" ? null : response.text,
        };
        if (response.toolCalls.length > 0) {
            assistantMessage.tool_calls = response.toolCalls.map((call) => ({
                id: call.id,
                type: "function",
                function: { name: call.name, arguments: call.arguments },
            }));
        }
        session.history.push(assistantMessage);
        if (response.toolCalls.length === 0) {
            return { assistantMessageId: messageId, finalContent: response.text };
        }
        for (const toolCall of response.toolCalls) {
            if (turn.aborted) {
                throw new src_1.TurnAbortedError();
            }
            const content = await executeToolCall(session, turn, forwarder, toolCall, messageId);
            session.history.push({
                role: "tool",
                tool_call_id: toolCall.id,
                content,
            });
        }
    }
    throw new Error("echo-harness exceeded maximum model steps");
}
async function shutdownEchoTurns() {
    const turns = new Set();
    for (const turn of activeTurns.values()) {
        turns.add(turn);
    }
    for (const session of sessions.values()) {
        if (session.activeTurn) {
            turns.add(session.activeTurn);
        }
    }
    const childExits = [];
    for (const turn of turns) {
        for (const exit of turn.childExits) {
            childExits.push(exit);
        }
    }
    for (const turn of turns) {
        turn.abort();
    }
    if (childExits.length > 0) {
        await Promise.race([
            Promise.allSettled(childExits).then(() => undefined),
            new Promise((resolve) => {
                const timer = setTimeout(resolve, 2000);
                timer.unref?.();
            }),
        ]);
    }
}
function createEchoHarness() {
    return {
        GetCapabilities() {
            return (0, src_1.buildCapabilities)({
                harnessName: "echo-harness",
                harnessVersion: "0.1.0",
                protocolVersion: src_1.ProtocolVersion,
                supportedProviderTypes: ["openai", "openai-compatible"],
                supportsSessionResume: false,
                supportsMcpServers: false,
                supportsMcpResources: false,
                supportsSkills: false,
                supportsSessionFork: false,
                denyFeedbackMode: 1,
                supportsPostToolContext: true,
                builtinTools: BUILTIN_TOOL_META.map((tool) => ({
                    name: tool.name,
                    category: tool.category,
                    pathArgKeys: tool.pathArgKeys,
                    expectsStreamStart: tool.expectsStreamStart,
                })),
            });
        },
        OpenSession(request) {
            const forkFrom = str(request.forkFromSessionId);
            if (forkFrom !== "") {
                return {
                    sessionId: "",
                    resumed: false,
                    error: {
                        category: 8,
                        httpStatusCode: 422,
                        message: "echo-harness does not support session fork",
                    },
                };
            }
            const requestedId = str(request.sessionId);
            const sessionId = requestedId !== "" ? requestedId : `echo-${(0, node_crypto_1.randomUUID)()}`;
            const namespace = (0, src_1.normalizeHostToolNamespace)(str(request.hostToolNamespace));
            const provider = normalizeProvider(request.provider);
            const workingDirectory = str(request.workingDirectory);
            const model = provider.modelId || str(request.model);
            const session = {
                id: sessionId,
                model,
                systemPrompt: str(request.systemPrompt),
                workingDirectory,
                provider,
                hostTools: normalizeHostTools(request.hostTools, namespace),
                hostToolNamespace: namespace,
                history: [],
            };
            sessions.set(sessionId, session);
            return { sessionId, resumed: false };
        },
        RunTurn(call) {
            const stream = call;
            const currentTurnRef = {};
            const forwarder = new src_1.TurnForwarder({
                writer: (frame) => {
                    if (!stream.writableEnded && !stream.destroyed) {
                        stream.write(frame);
                    }
                },
                hostToolNamespace: (0, src_1.normalizeHostToolNamespace)(undefined),
                onError: (err) => {
                    if (err instanceof src_1.TurnAbortedError) {
                        return;
                    }
                    console.error(errorMessage(err));
                    currentTurnRef.turn?.abort(err);
                },
            });
            let streamFinished = false;
            let sawHostData = false;
            const closeForwarderAndEnd = () => {
                if (streamFinished) {
                    return;
                }
                streamFinished = true;
                void forwarder
                    .close()
                    .catch(() => undefined)
                    .then(() => {
                    if (!stream.writableEnded && !stream.destroyed) {
                        stream.end?.();
                    }
                });
            };
            const cancelStream = () => {
                const turn = currentTurnRef.turn;
                if (turn) {
                    turn.abort();
                    activeTurns.delete(`${turn.sessionId}\u0000${turn.turnId}`);
                }
                forwarder.abortPending(new src_1.TurnAbortedError());
                void forwarder.close().catch(() => undefined);
            };
            call.on("cancelled", cancelStream);
            call.on("error", cancelStream);
            forwarder.setStartTurnHandler(async (start) => {
                const sessionId = str(start.sessionId);
                const turnId = str(start.turnId);
                const prompt = str(start.prompt);
                const session = sessions.get(sessionId);
                if (!session) {
                    await forwarder
                        .finishTurn({
                        turnId,
                        error: {
                            category: 7,
                            httpStatusCode: 404,
                            message: `session not found: ${sessionId}`,
                        },
                    })
                        .catch(() => undefined);
                    await forwarder.drain().catch(() => undefined);
                    closeForwarderAndEnd();
                    return;
                }
                if (session.activeTurn) {
                    session.activeTurn.abort();
                }
                const turn = createActiveTurn(sessionId, turnId, forwarder);
                session.activeTurn = turn;
                currentTurnRef.turn = turn;
                activeTurns.set(`${sessionId}\u0000${turnId}`, turn);
                forwarder.setHostToolNamespace(session.hostToolNamespace);
                try {
                    const result = await runEchoTurn(session, turn, prompt, forwarder);
                    await forwarder
                        .finishTurn({
                        turnId,
                        assistantMessageId: result.assistantMessageId,
                        finalContent: result.finalContent,
                    })
                        .catch(() => undefined);
                }
                catch (err) {
                    const aborted = err instanceof src_1.TurnAbortedError || turn.aborted;
                    const abortError = turn.abortError;
                    const message = aborted
                        ? abortError instanceof Error && !(abortError instanceof src_1.TurnAbortedError)
                            ? abortError.message
                            : "turn aborted"
                        : errorMessage(err);
                    await forwarder
                        .finishTurn({
                        turnId,
                        error: {
                            category: 9,
                            httpStatusCode: 0,
                            message,
                        },
                    })
                        .catch(() => undefined);
                }
                finally {
                    activeTurns.delete(`${sessionId}\u0000${turnId}`);
                    if (session.activeTurn === turn) {
                        session.activeTurn = undefined;
                    }
                    if (currentTurnRef.turn === turn) {
                        currentTurnRef.turn = undefined;
                    }
                }
                await forwarder.drain().catch(() => undefined);
                closeForwarderAndEnd();
            });
            stream.on("data", (frame) => {
                sawHostData = true;
                void forwarder.handleHostFrame(frame).catch((err) => {
                    if (!(err instanceof src_1.TurnAbortedError)) {
                        console.error(errorMessage(err));
                    }
                });
            });
            stream.on("end", () => {
                if (!sawHostData && !currentTurnRef.turn) {
                    closeForwarderAndEnd();
                }
            });
        },
        AbortTurn(request) {
            const sessionId = str(request.sessionId);
            const turnId = str(request.turnId);
            const turn = activeTurns.get(`${sessionId}\u0000${turnId}`);
            if (turn) {
                turn.abort();
            }
            return {};
        },
        CloseSession(request) {
            const sessionId = str(request.sessionId);
            const session = sessions.get(sessionId);
            if (session) {
                if (session.activeTurn) {
                    session.activeTurn.abort();
                }
                const turn = session.activeTurn;
                if (turn) {
                    activeTurns.delete(`${sessionId}\u0000${turn.turnId}`);
                }
                sessions.delete(sessionId);
            }
            return {};
        },
        ResumeSession(request) {
            const sessionId = str(request.sessionId);
            if (sessions.has(sessionId)) {
                return {};
            }
            return {
                error: {
                    category: 7,
                    httpStatusCode: 404,
                    message: `session not found: ${sessionId}`,
                },
            };
        },
        ReadMCPResource(_request) {
            return {
                contents: [],
                error: {
                    category: 8,
                    httpStatusCode: 422,
                    message: "echo-harness does not support MCP resources",
                },
            };
        },
    };
}
async function main() {
    const handle = await (0, src_1.serve)(createEchoHarness(), process.env, {
        onShutdown: shutdownEchoTurns,
    });
    await handle.done;
    await shutdownEchoTurns();
    process.exit(0);
}
if (require.main === module) {
    main().catch((err) => {
        console.error(errorMessage(err));
        process.exit(1);
    });
}
