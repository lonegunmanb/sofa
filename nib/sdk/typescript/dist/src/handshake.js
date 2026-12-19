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
exports.selectServeTransport = selectServeTransport;
exports.scrubPluginEnv = scrubPluginEnv;
exports.prepareServeConfig = prepareServeConfig;
exports.generateServerCert = generateServerCert;
exports.serve = serve;
const crypto = __importStar(require("node:crypto"));
const fs = __importStar(require("node:fs"));
const os = __importStar(require("node:os"));
const path = __importStar(require("node:path"));
const grpc = __importStar(require("@grpc/grpc-js"));
const protoLoader = __importStar(require("@grpc/proto-loader"));
const forge = __importStar(require("node-forge"));
const manifest_1 = require("./manifest");
function selectServeTransport(cfg, env = process.env, platform = process.platform) {
    if (cfg.containerTCP) {
        return { network: "tcp", host: "0.0.0.0", port: cfg.port, socketDir: "" };
    }
    if (platform === "win32") {
        // go-plugin defaults MinPort/MaxPort to 0; Node on Windows cannot listen
        // on filesystem Unix socket paths, so bind a loopback ephemeral TCP port
        // and advertise the actual port in the handshake.
        return { network: "tcp", host: "127.0.0.1", port: 0, socketDir: "" };
    }
    return {
        network: "unix",
        host: "",
        port: 0,
        socketDir: (env.PLUGIN_UNIX_SOCKET_DIR ?? "").trim(),
    };
}
const PROTO_FILE_OPTIONS = {
    keepCase: false,
    longs: String,
    enums: Number,
    defaults: true,
    oneofs: true,
};
function scrubPluginEnv(env = process.env) {
    for (const key of Object.keys(env)) {
        if (key === manifest_1.Handshake.MagicCookieKey || key.startsWith("PLUGIN_")) {
            delete env[key];
        }
    }
}
function containerTCPPortFromEnv(env) {
    if ((env.PLUGIN_UNIX_SOCKET_DIR ?? "").trim() !== "") {
        return { port: 0, enabled: false };
    }
    const minStr = (env.PLUGIN_MIN_PORT ?? "").trim();
    const maxStr = (env.PLUGIN_MAX_PORT ?? "").trim();
    if (minStr === "" || minStr !== maxStr) {
        return { port: 0, enabled: false };
    }
    const port = Number.parseInt(minStr, 10);
    if (!Number.isInteger(port) || port <= 0 || port > 65535 || String(port) !== minStr) {
        return { port: 0, enabled: false };
    }
    return { port, enabled: true };
}
function negotiateProtocolVersion(raw) {
    if (raw.trim() === "") {
        return manifest_1.ProtocolVersion;
    }
    for (const part of raw.split(",")) {
        const value = Number.parseInt(part.trim(), 10);
        if (Number.isInteger(value) && value === manifest_1.ProtocolVersion) {
            return value;
        }
    }
    throw new Error(`incompatible nib.harness protocol versions ${JSON.stringify(raw)} (require ${manifest_1.ProtocolVersion})`);
}
function prepareServeConfig(env = process.env) {
    const cookieOK = env[manifest_1.Handshake.MagicCookieKey] === manifest_1.Handshake.MagicCookieValue;
    const clientCert = env.PLUGIN_CLIENT_CERT ?? "";
    if (!cookieOK) {
        scrubPluginEnv(env);
        throw new Error("this binary is a nib.harness.v2 plugin and must be launched by a nib host");
    }
    let negotiated;
    try {
        negotiated = negotiateProtocolVersion(env.PLUGIN_PROTOCOL_VERSIONS ?? "");
    }
    catch (err) {
        scrubPluginEnv(env);
        throw err;
    }
    const tcp = containerTCPPortFromEnv(env);
    if (tcp.enabled && clientCert.trim() === "") {
        scrubPluginEnv(env);
        throw new Error("PLUGIN_CLIENT_CERT is required in container TCP mode (AutoMTLS is mandatory)");
    }
    return {
        containerTCP: tcp.enabled,
        port: tcp.port,
        clientCertPEM: clientCert,
        negotiatedVersion: negotiated,
    };
}
function generateServerCert() {
    const { publicKey, privateKey } = crypto.generateKeyPairSync("rsa", {
        modulusLength: 4096,
        publicKeyEncoding: { type: "spki", format: "pem" },
        privateKeyEncoding: { type: "pkcs8", format: "pem" },
    });
    const forgePublic = forge.pki.publicKeyFromPem(publicKey);
    const forgePrivate = forge.pki.privateKeyFromPem(privateKey);
    const cert = forge.pki.createCertificate();
    cert.publicKey = forgePublic;
    cert.serialNumber = `01${crypto.randomBytes(15).toString("hex")}`;
    cert.validity.notBefore = new Date(Date.now() - 30_000);
    cert.validity.notAfter = new Date(Date.now() + 24 * 60 * 60 * 1000);
    const attrs = [
        { name: "commonName", value: "localhost" },
        { name: "organizationName", value: "nib" },
    ];
    cert.setSubject(attrs);
    cert.setIssuer(attrs);
    cert.setExtensions([
        { name: "basicConstraints", cA: true, critical: true },
        {
            name: "keyUsage",
            digitalSignature: true,
            keyEncipherment: true,
            keyCertSign: true,
            critical: true,
        },
        { name: "extKeyUsage", serverAuth: true, clientAuth: true },
        {
            name: "subjectAltName",
            altNames: [
                { type: 2, value: "localhost" },
                { type: 7, ip: "127.0.0.1" },
            ],
        },
    ]);
    cert.sign(forgePrivate, forge.md.sha256.create());
    const certPem = forge.pki.certificateToPem(cert);
    const der = Buffer.from(certPem
        .replace(/-----BEGIN CERTIFICATE-----/g, "")
        .replace(/-----END CERTIFICATE-----/g, "")
        .replace(/\s+/g, ""), "base64");
    return {
        certPem,
        keyPem: privateKey,
        derBase64: der.toString("base64").replace(/=+$/, ""),
    };
}
function resolveProtoDir() {
    const candidates = [
        path.resolve(__dirname, "..", "..", "proto"),
        path.resolve(__dirname, "..", "proto"),
        path.resolve(process.cwd(), "proto"),
    ];
    for (const candidate of candidates) {
        if (fs.existsSync(path.join(candidate, "nib", "harness", "v2", "harness.proto"))) {
            return candidate;
        }
    }
    return candidates[0];
}
function toGrpcError(err) {
    if (err && typeof err === "object" && "code" in err && "message" in err) {
        return err;
    }
    const message = err instanceof Error ? err.message : String(err);
    const serviceError = new Error(message);
    serviceError.code = grpc.status.INTERNAL;
    return serviceError;
}
function failRunTurnStream(call, err) {
    const stream = call;
    if (stream.destroyed || stream.writableEnded) {
        return;
    }
    try {
        // Destroying the duplex stream bypasses grpc-js's status-sending _final
        // path; emitting 'error' sets pendingStatus and ends the stream with a
        // non-OK status visible to the host.
        stream.emit?.("error", toGrpcError(err));
    }
    catch {
        // stream already closed
    }
}
function buildCredentials(clientCertPEM) {
    if (clientCertPEM.trim() === "") {
        return {
            credentials: grpc.ServerCredentials.createInsecure(),
            serverCertPem: "",
            serverCertBase64: "",
        };
    }
    try {
        // Validate the client certificate PEM (go-plugin AutoMTLS sends a self-signed cert).
        new crypto.X509Certificate(clientCertPEM);
    }
    catch {
        throw new Error("failed to parse PLUGIN_CLIENT_CERT PEM");
    }
    const generated = generateServerCert();
    const credentials = grpc.ServerCredentials.createSsl(Buffer.from(clientCertPEM), [
        {
            private_key: Buffer.from(generated.keyPem),
            cert_chain: Buffer.from(generated.certPem),
        },
    ], true);
    return {
        credentials,
        serverCertPem: generated.certPem,
        serverCertBase64: generated.derBase64,
    };
}
function registerHealthService(server) {
    const protoDir = resolveProtoDir();
    const healthDef = protoLoader.loadSync(path.join(protoDir, "grpc", "health", "v1", "health.proto"), PROTO_FILE_OPTIONS);
    const healthPkg = grpc.loadPackageDefinition(healthDef);
    const healthService = healthPkg.grpc.health.v1.Health.service;
    const checkService = (service) => (service ?? "") === "" || service === "plugin";
    server.addService(healthService, {
        Check: (call, callback) => {
            const service = call.request?.service;
            if (checkService(service)) {
                callback(null, { status: 1 });
                return;
            }
            callback({
                code: grpc.status.NOT_FOUND,
                message: `unknown service ${service ?? ""}`,
            });
        },
        Watch: (call) => {
            if (checkService(call.request?.service)) {
                call.write({ status: 1 });
                return;
            }
            call.emit("error", {
                code: grpc.status.NOT_FOUND,
                message: `unknown service ${call.request?.service ?? ""}`,
            });
        },
    });
}
function emptySerializer() {
    return Buffer.alloc(0);
}
function emptyDeserializer() {
    return {};
}
function registerControllerService(server, stop) {
    const serviceDefinition = {
        Shutdown: {
            path: "/plugin.GRPCController/Shutdown",
            requestStream: false,
            responseStream: false,
            requestSerialize: emptySerializer,
            requestDeserialize: emptyDeserializer,
            responseSerialize: emptySerializer,
            responseDeserialize: emptyDeserializer,
        },
    };
    server.addService(serviceDefinition, {
        Shutdown: (_call, callback) => {
            callback(null, {});
            setImmediate(() => {
                void stop();
            });
        },
    });
}
function registerAgentHarnessService(server, impl) {
    const protoDir = resolveProtoDir();
    const def = protoLoader.loadSync(path.join(protoDir, "nib", "harness", "v2", "harness.proto"), PROTO_FILE_OPTIONS);
    const pkg = grpc.loadPackageDefinition(def);
    const service = pkg.nib.harness.v2.AgentHarness.service;
    const unary = (methodName) => (call, callback) => {
        const fn = impl[methodName];
        if (typeof fn !== "function") {
            callback({
                code: grpc.status.UNIMPLEMENTED,
                message: `${String(methodName)} is not implemented`,
            });
            return;
        }
        try {
            const request = call.request;
            const normalized = methodName === "OpenSession" ? (0, manifest_1.normalizeOpenSessionRequest)(request) : request;
            Promise.resolve(fn.call(impl, normalized)).then((response) => callback(null, response), (err) => callback(toGrpcError(err)));
        }
        catch (err) {
            callback(toGrpcError(err));
        }
    };
    server.addService(service, {
        GetCapabilities: unary("GetCapabilities"),
        OpenSession: unary("OpenSession"),
        RunTurn: (call) => {
            try {
                const result = impl.RunTurn(call);
                if (result && typeof result.catch === "function") {
                    result.catch((err) => {
                        failRunTurnStream(call, err);
                    });
                }
            }
            catch (err) {
                failRunTurnStream(call, err);
            }
        },
        AbortTurn: unary("AbortTurn"),
        ResumeSession: unary("ResumeSession"),
        ReadMCPResource: unary("ReadMCPResource"),
        CloseSession: unary("CloseSession"),
    });
}
async function serve(impl, env = process.env, options = {}) {
    const cfg = prepareServeConfig(env);
    const selection = selectServeTransport(cfg, env, options.platform ?? process.platform);
    if (selection.network === "tcp" && cfg.clientCertPEM.trim() === "") {
        scrubPluginEnv(env);
        throw new Error("PLUGIN_CLIENT_CERT is required for TCP transport (AutoMTLS is mandatory)");
    }
    const { credentials, serverCertPem, serverCertBase64 } = buildCredentials(cfg.clientCertPEM);
    const network = selection.network;
    let address = "";
    let bindTarget = "";
    let ownedDir = "";
    let socketPath = "";
    let cleanupDir = () => undefined;
    if (selection.network === "tcp") {
        bindTarget = `${selection.host}:${selection.port}`;
        address = bindTarget;
    }
    else {
        let dir = selection.socketDir;
        if (dir === "") {
            dir = fs.mkdtempSync(path.join(os.tmpdir(), "nib-harness-v2-"));
            ownedDir = dir;
        }
        else {
            fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
        }
        socketPath = path.join(dir, `nib-harness-${process.pid}.sock`);
        try {
            fs.unlinkSync(socketPath);
        }
        catch {
            // socket does not exist yet
        }
        address = socketPath;
        bindTarget = `unix://${socketPath}`;
        cleanupDir = () => {
            try {
                fs.unlinkSync(socketPath);
            }
            catch {
                // socket already removed
            }
            if (ownedDir !== "") {
                fs.rmSync(ownedDir, { recursive: true, force: true });
            }
        };
    }
    const server = new grpc.Server({
        "grpc.max_receive_message_length": 0x7fffffff,
        "grpc.max_send_message_length": 0x7fffffff,
    });
    let resolveDone = () => undefined;
    const done = new Promise((resolve) => {
        resolveDone = resolve;
    });
    let stopped = false;
    let finished = false;
    const signalHandlers = [];
    const finish = () => {
        if (finished) {
            return;
        }
        finished = true;
        cleanupDir();
        for (const { signal, handler } of signalHandlers) {
            process.removeListener(signal, handler);
        }
        resolveDone();
    };
    const stop = () => {
        if (stopped) {
            return done;
        }
        stopped = true;
        return new Promise((resolve) => {
            let completed = false;
            let forceTimer;
            const complete = () => {
                if (completed) {
                    return;
                }
                completed = true;
                if (forceTimer) {
                    clearTimeout(forceTimer);
                }
                finish();
                resolve();
            };
            const shutdownServer = () => {
                forceTimer = setTimeout(() => {
                    try {
                        server.forceShutdown();
                    }
                    catch {
                        // server already stopped
                    }
                    complete();
                }, 500);
                forceTimer.unref?.();
                try {
                    server.tryShutdown(() => complete());
                }
                catch {
                    complete();
                }
            };
            if (options.onShutdown) {
                void Promise.resolve()
                    .then(() => options.onShutdown?.())
                    .catch(() => undefined)
                    .then(shutdownServer);
            }
            else {
                shutdownServer();
            }
        });
    };
    registerHealthService(server);
    registerControllerService(server, stop);
    registerAgentHarnessService(server, impl);
    const boundPort = await new Promise((resolve, reject) => {
        server.bindAsync(bindTarget, credentials, (err, port) => {
            if (err) {
                reject(err);
                return;
            }
            resolve(port);
        });
    }).catch((err) => {
        cleanupDir();
        throw err;
    });
    if (selection.network === "tcp") {
        const actualPort = boundPort > 0 ? boundPort : selection.port;
        address = `${selection.host}:${actualPort}`;
    }
    server.start();
    const info = {
        coreProtocolVersion: manifest_1.CoreProtocolVersion,
        protocolVersion: cfg.negotiatedVersion,
        network,
        address,
        serverCertBase64,
    };
    const handshakeLine = `${info.coreProtocolVersion}|${info.protocolVersion}|${info.network}|${info.address}|grpc|${info.serverCertBase64}`;
    process.stdout.write(`${handshakeLine}\n`);
    scrubPluginEnv(env);
    const stdout = process.stdout;
    stdout.write = (...args) => process.stderr.write(...args);
    for (const signal of ["SIGINT", "SIGTERM"]) {
        const handler = () => {
            void stop();
        };
        process.on(signal, handler);
        signalHandlers.push({ signal, handler });
    }
    return {
        info,
        handshakeLine,
        serverCertBase64,
        serverCertPem,
        done,
        stop,
    };
}
