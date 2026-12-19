import { type AgentHarnessImplementation } from "../src";
export declare class ProviderStreamError extends Error {
    readonly code: string;
    constructor(code: string, message: string);
}
export declare function createEchoHarness(): AgentHarnessImplementation;
export declare function main(): Promise<void>;
