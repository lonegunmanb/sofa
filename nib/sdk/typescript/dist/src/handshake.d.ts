import * as grpc from "@grpc/grpc-js";
export interface AgentHarnessImplementation {
    GetCapabilities: (request: Record<string, unknown>) => unknown | Promise<unknown>;
    OpenSession: (request: Record<string, unknown>) => unknown | Promise<unknown>;
    RunTurn: (call: grpc.ServerDuplexStream<unknown, unknown>) => void | Promise<void>;
    AbortTurn: (request: Record<string, unknown>) => unknown | Promise<unknown>;
    ResumeSession: (request: Record<string, unknown>) => unknown | Promise<unknown>;
    ReadMCPResource: (request: Record<string, unknown>) => unknown | Promise<unknown>;
    CloseSession: (request: Record<string, unknown>) => unknown | Promise<unknown>;
}
export interface HandshakeInfo {
    coreProtocolVersion: number;
    protocolVersion: number;
    network: "unix" | "tcp";
    address: string;
    serverCertBase64: string;
}
export interface ServeHandle {
    info: HandshakeInfo;
    handshakeLine: string;
    serverCertBase64: string;
    serverCertPem: string;
    done: Promise<void>;
    stop: () => Promise<void>;
}
interface ServeConfig {
    containerTCP: boolean;
    port: number;
    clientCertPEM: string;
    negotiatedVersion: number;
}
export interface ServeOptions {
    onShutdown?: () => void | Promise<void>;
    platform?: NodeJS.Platform;
}
export interface ServeTransportSelection {
    network: "unix" | "tcp";
    host: string;
    port: number;
    socketDir: string;
}
export declare function selectServeTransport(cfg: Pick<ServeConfig, "containerTCP" | "port">, env?: NodeJS.ProcessEnv, platform?: NodeJS.Platform): ServeTransportSelection;
export declare function scrubPluginEnv(env?: NodeJS.ProcessEnv): void;
export declare function prepareServeConfig(env?: NodeJS.ProcessEnv): ServeConfig;
export declare function generateServerCert(): {
    certPem: string;
    keyPem: string;
    derBase64: string;
};
export declare function serve(impl: AgentHarnessImplementation, env?: NodeJS.ProcessEnv, options?: ServeOptions): Promise<ServeHandle>;
export {};
