"use strict";
Object.defineProperty(exports, "__esModule", { value: true });
exports.ToolCategory = exports.DefaultHostToolNamespace = exports.ProtocolVersion = exports.CoreProtocolVersion = exports.Handshake = void 0;
exports.buildCapabilities = buildCapabilities;
exports.normalizeHostToolNamespace = normalizeHostToolNamespace;
exports.hostToolPrefix = hostToolPrefix;
exports.isHostToolName = isHostToolName;
exports.isHostTool = isHostTool;
exports.qualifyHostToolName = qualifyHostToolName;
exports.restoreHostToolName = restoreHostToolName;
exports.normalizeOpenSessionRequest = normalizeOpenSessionRequest;
exports.Handshake = {
    MagicCookieKey: "NIB_HARNESS_PLUGIN",
    MagicCookieValue: "nib-harness-v2",
};
exports.CoreProtocolVersion = 1;
exports.ProtocolVersion = 2;
exports.DefaultHostToolNamespace = "nib_host";
var ToolCategory;
(function (ToolCategory) {
    ToolCategory[ToolCategory["Unspecified"] = 0] = "Unspecified";
    ToolCategory[ToolCategory["Read"] = 1] = "Read";
    ToolCategory[ToolCategory["Write"] = 2] = "Write";
    ToolCategory[ToolCategory["Exec"] = 3] = "Exec";
    ToolCategory[ToolCategory["Meta"] = 4] = "Meta";
})(ToolCategory || (exports.ToolCategory = ToolCategory = {}));
function validateBuiltinTools(raw) {
    if (!Array.isArray(raw) || raw.length === 0) {
        throw new Error("builtinTools must be a non-empty array");
    }
    const seen = new Set();
    const tools = [];
    for (const tool of raw) {
        if (!tool || typeof tool !== "object") {
            throw new Error("builtinTools entries must be objects");
        }
        const name = typeof tool.name === "string" ? tool.name.trim() : "";
        if (name === "") {
            throw new Error("builtinTools entries require a non-empty name");
        }
        if (seen.has(name)) {
            throw new Error(`duplicate builtin tool name: ${name}`);
        }
        seen.add(name);
        const category = typeof tool.category === "number" ? tool.category : ToolCategory.Unspecified;
        if (!Number.isInteger(category) ||
            category <= ToolCategory.Unspecified ||
            category > ToolCategory.Meta) {
            const label = category === ToolCategory.Unspecified
                ? "TOOL_CATEGORY_UNSPECIFIED"
                : `category ${category}`;
            throw new Error(`builtin tool ${name} has invalid category ${label}`);
        }
        const pathArgKeys = (tool.pathArgKeys ?? []).map((key) => {
            if (typeof key !== "string" || key.trim() === "") {
                throw new Error(`builtin tool ${name} has an invalid pathArgKey`);
            }
            return key;
        });
        tools.push({
            name,
            category,
            pathArgKeys,
            expectsStreamStart: Boolean(tool.expectsStreamStart),
        });
    }
    return tools;
}
function buildCapabilities(input) {
    if (!input || typeof input !== "object") {
        throw new Error("capabilities input is required");
    }
    const protocolVersion = input.protocolVersion ?? exports.ProtocolVersion;
    if (protocolVersion !== exports.ProtocolVersion) {
        throw new Error(`protocolVersion must be ${exports.ProtocolVersion}, got ${String(protocolVersion)}`);
    }
    const harnessName = typeof input.harnessName === "string" ? input.harnessName.trim() : "";
    if (harnessName === "") {
        throw new Error("harnessName must be non-empty");
    }
    const denyFeedbackMode = input.denyFeedbackMode ?? 0;
    if (!Number.isInteger(denyFeedbackMode) || denyFeedbackMode < 0 || denyFeedbackMode > 2) {
        throw new Error(`invalid denyFeedbackMode: ${String(denyFeedbackMode)}`);
    }
    const harnessVersion = input.harnessVersion === undefined ? "0.0.0" : input.harnessVersion.trim();
    if (harnessVersion === "") {
        throw new Error("harnessVersion must be non-empty");
    }
    const supportedProviderTypes = (input.supportedProviderTypes ?? []).map(String);
    return {
        harnessName,
        harnessVersion,
        protocolVersion: exports.ProtocolVersion,
        supportedProviderTypes,
        supportsSessionResume: Boolean(input.supportsSessionResume),
        supportsMcpServers: Boolean(input.supportsMcpServers),
        supportsMcpResources: Boolean(input.supportsMcpResources),
        supportsSkills: Boolean(input.supportsSkills),
        supportsSessionFork: Boolean(input.supportsSessionFork),
        denyFeedbackMode,
        supportsPostToolContext: Boolean(input.supportsPostToolContext),
        builtinTools: validateBuiltinTools(input.builtinTools),
    };
}
function normalizeHostToolNamespace(namespace) {
    if (namespace === undefined || namespace === null) {
        return exports.DefaultHostToolNamespace;
    }
    const trimmed = namespace.trim();
    if (trimmed === "") {
        return exports.DefaultHostToolNamespace;
    }
    return trimmed;
}
function hostToolPrefix(namespace) {
    return `mcp__${normalizeHostToolNamespace(namespace)}__`;
}
function isHostToolName(toolName) {
    if (!toolName.startsWith("mcp__")) {
        return false;
    }
    return toolName.indexOf("__", "mcp__".length) > "mcp__".length;
}
function isHostTool(toolName, namespace) {
    return toolName.startsWith(hostToolPrefix(namespace));
}
function qualifyHostToolName(toolName, namespace) {
    if (isHostToolName(toolName)) {
        return toolName;
    }
    return `${hostToolPrefix(namespace)}${toolName}`;
}
function restoreHostToolName(toolName, namespace) {
    const prefix = hostToolPrefix(namespace);
    return toolName.startsWith(prefix) ? toolName.slice(prefix.length) : toolName;
}
function normalizeOpenSessionRequest(request) {
    return {
        ...request,
        hostToolNamespace: normalizeHostToolNamespace(request.hostToolNamespace),
    };
}
