export declare const Handshake: {
    readonly MagicCookieKey: "NIB_HARNESS_PLUGIN";
    readonly MagicCookieValue: "nib-harness-v2";
};
export declare const CoreProtocolVersion = 1;
export declare const ProtocolVersion = 2;
export declare const DefaultHostToolNamespace = "nib_host";
export declare enum ToolCategory {
    Unspecified = 0,
    Read = 1,
    Write = 2,
    Exec = 3,
    Meta = 4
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
export declare function buildCapabilities(input: CapabilitiesInput): CapabilitiesResponse;
export declare function normalizeHostToolNamespace(namespace?: string | null): string;
export declare function hostToolPrefix(namespace?: string | null): string;
export declare function isHostToolName(toolName: string): boolean;
export declare function isHostTool(toolName: string, namespace?: string | null): boolean;
export declare function qualifyHostToolName(toolName: string, namespace?: string | null): string;
export declare function restoreHostToolName(toolName: string, namespace?: string | null): string;
export declare function normalizeOpenSessionRequest<T extends {
    hostToolNamespace?: string;
}>(request: T): T;
