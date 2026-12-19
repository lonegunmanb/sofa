export const Handshake = {
  MagicCookieKey: "NIB_HARNESS_PLUGIN",
  MagicCookieValue: "nib-harness-v2",
} as const;

export const CoreProtocolVersion = 1;
export const ProtocolVersion = 2;
export const DefaultHostToolNamespace = "nib_host";

export enum ToolCategory {
  Unspecified = 0,
  Read = 1,
  Write = 2,
  Exec = 3,
  Meta = 4,
}

export interface BuiltinToolSpecInput {
  name: string;
  category: ToolCategory | number;
  pathArgKeys?: string[];
  expectsStreamStart?: boolean;
}

export interface BuiltinToolSpec {
  name: string;
  category: number;
  pathArgKeys: string[];
  expectsStreamStart: boolean;
}

export interface CapabilitiesInput {
  harnessName: string;
  harnessVersion?: string;
  protocolVersion?: number;
  supportedProviderTypes?: string[];
  supportsSessionResume?: boolean;
  supportsMcpServers?: boolean;
  supportsMcpResources?: boolean;
  supportsSkills?: boolean;
  supportsSessionFork?: boolean;
  denyFeedbackMode?: number;
  supportsPostToolContext?: boolean;
  builtinTools: BuiltinToolSpecInput[];
}

export interface CapabilitiesResponse {
  harnessName: string;
  harnessVersion: string;
  protocolVersion: number;
  supportedProviderTypes: string[];
  supportsSessionResume: boolean;
  supportsMcpServers: boolean;
  supportsMcpResources: boolean;
  supportsSkills: boolean;
  supportsSessionFork: boolean;
  denyFeedbackMode: number;
  supportsPostToolContext: boolean;
  builtinTools: BuiltinToolSpec[];
}

function validateBuiltinTools(raw: BuiltinToolSpecInput[]): BuiltinToolSpec[] {
  if (!Array.isArray(raw) || raw.length === 0) {
    throw new Error("builtinTools must be a non-empty array");
  }
  const seen = new Set<string>();
  const tools: BuiltinToolSpec[] = [];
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
    if (
      !Number.isInteger(category) ||
      category <= ToolCategory.Unspecified ||
      category > ToolCategory.Meta
    ) {
      const label =
        category === ToolCategory.Unspecified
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

export function buildCapabilities(input: CapabilitiesInput): CapabilitiesResponse {
  if (!input || typeof input !== "object") {
    throw new Error("capabilities input is required");
  }
  const protocolVersion = input.protocolVersion ?? ProtocolVersion;
  if (protocolVersion !== ProtocolVersion) {
    throw new Error(
      `protocolVersion must be ${ProtocolVersion}, got ${String(protocolVersion)}`,
    );
  }
  const harnessName = typeof input.harnessName === "string" ? input.harnessName.trim() : "";
  if (harnessName === "") {
    throw new Error("harnessName must be non-empty");
  }
  const denyFeedbackMode = input.denyFeedbackMode ?? 0;
  if (!Number.isInteger(denyFeedbackMode) || denyFeedbackMode < 0 || denyFeedbackMode > 2) {
    throw new Error(`invalid denyFeedbackMode: ${String(denyFeedbackMode)}`);
  }
  const harnessVersion =
    input.harnessVersion === undefined ? "0.0.0" : input.harnessVersion.trim();
  if (harnessVersion === "") {
    throw new Error("harnessVersion must be non-empty");
  }
  const supportedProviderTypes = (input.supportedProviderTypes ?? []).map(String);
  return {
    harnessName,
    harnessVersion,
    protocolVersion: ProtocolVersion,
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

export function normalizeHostToolNamespace(namespace?: string | null): string {
  if (namespace === undefined || namespace === null) {
    return DefaultHostToolNamespace;
  }
  const trimmed = namespace.trim();
  if (trimmed === "") {
    return DefaultHostToolNamespace;
  }
  return trimmed;
}

export function hostToolPrefix(namespace?: string | null): string {
  return `mcp__${normalizeHostToolNamespace(namespace)}__`;
}

export function isHostToolName(toolName: string): boolean {
  if (!toolName.startsWith("mcp__")) {
    return false;
  }
  return toolName.indexOf("__", "mcp__".length) > "mcp__".length;
}

export function isHostTool(toolName: string, namespace?: string | null): boolean {
  return toolName.startsWith(hostToolPrefix(namespace));
}

export function qualifyHostToolName(toolName: string, namespace?: string | null): string {
  if (isHostToolName(toolName)) {
    return toolName;
  }
  return `${hostToolPrefix(namespace)}${toolName}`;
}

export function restoreHostToolName(toolName: string, namespace?: string | null): string {
  const prefix = hostToolPrefix(namespace);
  return toolName.startsWith(prefix) ? toolName.slice(prefix.length) : toolName;
}

export function normalizeOpenSessionRequest<T extends { hostToolNamespace?: string }>(
  request: T,
): T {
  return {
    ...request,
    hostToolNamespace: normalizeHostToolNamespace(request.hostToolNamespace),
  };
}
