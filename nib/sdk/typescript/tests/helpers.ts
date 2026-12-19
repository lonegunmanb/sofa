import * as crypto from "node:crypto";
import * as http from "node:http";
import * as net from "node:net";
import * as fs from "node:fs";
import * as path from "node:path";
import * as forge from "node-forge";
import * as grpc from "@grpc/grpc-js";
import * as protoLoader from "@grpc/proto-loader";

export interface ClientCertificate {
  certPem: string;
  keyPem: string;
}

export function generateClientCertificate(): ClientCertificate {
  const { publicKey, privateKey } = crypto.generateKeyPairSync("rsa", {
    modulusLength: 2048,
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
    { name: "keyUsage", digitalSignature: true, keyCertSign: true, critical: true },
    { name: "extKeyUsage", clientAuth: true, serverAuth: true },
  ]);
  cert.sign(forgePrivate, forge.md.sha256.create());
  return {
    certPem: forge.pki.certificateToPem(cert),
    keyPem: privateKey,
  };
}

export function serverCertPemFromBase64(base64Der: string): string {
  const padding = "=".repeat((4 - (base64Der.length % 4)) % 4);
  const base64 = (base64Der + padding).replace(/(.{64})/g, "$1\n").trim();
  return `-----BEGIN CERTIFICATE-----\n${base64}\n-----END CERTIFICATE-----\n`;
}

export function buildClientCredentials(
  serverCertBase64: string,
  client?: ClientCertificate,
): grpc.ChannelCredentials {
  if (!client) {
    return grpc.credentials.createInsecure();
  }
  const serverPem = serverCertPemFromBase64(serverCertBase64);
  return grpc.credentials.createSsl(
    Buffer.from(serverPem),
    Buffer.from(client.keyPem),
    Buffer.from(client.certPem),
    { checkServerIdentity: () => undefined },
  );
}

export function grpcClientOptions(): grpc.ClientOptions {
  return {
    "grpc.ssl_target_name_override": "localhost",
  };
}

export function loadHealthPackage(protoDir: string): Record<string, any> {
  const definition = protoLoader.loadSync(
    path.join(protoDir, "grpc", "health", "v1", "health.proto"),
    { keepCase: false, longs: String, enums: Number, defaults: true, oneofs: true },
  );
  return grpc.loadPackageDefinition(definition) as Record<string, any>;
}

export function loadHarnessPackage(protoDir: string): Record<string, any> {
  const definition = protoLoader.loadSync(
    path.join(protoDir, "nib", "harness", "v2", "harness.proto"),
    { keepCase: false, longs: String, enums: Number, defaults: true, oneofs: true },
  );
  return grpc.loadPackageDefinition(definition) as Record<string, any>;
}

export function checkHealth(
  health: Record<string, any>,
  target: string,
  credentials: grpc.ChannelCredentials,
  service: string,
): Promise<{ status: number }> {
  return new Promise((resolve, reject) => {
    const client = new health.grpc.health.v1.Health(target, credentials, grpcClientOptions());
    client.check({ service }, (err: grpc.ServiceError | null, response: { status: number }) => {
      client.close();
      if (err) {
        reject(err);
        return;
      }
      resolve(response);
    });
  });
}

export function shutdownPlugin(
  target: string,
  credentials: grpc.ChannelCredentials,
): Promise<void> {
  return new Promise((resolve, reject) => {
    const client = new grpc.Client(target, credentials, grpcClientOptions());
    client.makeUnaryRequest(
      "/plugin.GRPCController/Shutdown",
      (value: unknown) => Buffer.alloc(0),
      (value: Buffer) => value,
      {},
      new grpc.Metadata(),
      (err: grpc.ServiceError | null) => {
        client.close();
        if (err) {
          reject(err);
          return;
        }
        resolve();
      },
    );
  });
}

export async function reserveFreePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.on("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      if (!address || typeof address === "string") {
        server.close();
        reject(new Error("failed to reserve free port"));
        return;
      }
      const port = address.port;
      server.close(() => resolve(port));
    });
  });
}

export function waitForLine(stream: NodeJS.ReadableStream): Promise<string> {
  return new Promise((resolve) => {
    let buffer = "";
    const onData = (chunk: Buffer | string) => {
      buffer += chunk.toString();
      const index = buffer.indexOf("\n");
      if (index !== -1) {
        stream.removeListener("data", onData);
        resolve(buffer.slice(0, index));
      }
    };
    stream.on("data", onData);
  });
}

export function waitForExit(
  child: import("node:child_process").ChildProcess,
  timeoutMs = 5000,
): Promise<{ code: number | null; signal: NodeJS.Signals | null }> {
  return new Promise((resolve, reject) => {
    if (child.exitCode !== null) {
      resolve({ code: child.exitCode, signal: child.signalCode });
      return;
    }
    const timer = setTimeout(() => {
      child.kill("SIGKILL");
      reject(new Error("timed out waiting for child exit"));
    }, timeoutMs);
    child.once("exit", (code, signal) => {
      clearTimeout(timer);
      resolve({ code, signal });
    });
  });
}

export function repoProtoDir(): string {
  return path.resolve(__dirname, "..", "proto");
}

export function packageRoot(): string {
  return path.resolve(__dirname, "..");
}

export function existsNoEqualSign(base64: string): boolean {
  return /^[A-Za-z0-9+/]+$/.test(base64);
}

export function readText(filePath: string): string {
  return fs.readFileSync(filePath, "utf8");
}

export interface SseRequestRecord {
  url: string;
  body: any;
}

export interface SseReply {
  status?: number;
  events?: string[];
}

export interface SseServerHandle {
  baseUrl: string;
  requests: SseRequestRecord[];
  close: () => Promise<void>;
}

export async function startSseServer(
  handler: (body: any, index: number, request: SseRequestRecord) => SseReply | Promise<SseReply>,
): Promise<SseServerHandle> {
  const requests: SseRequestRecord[] = [];
  const server = http.createServer((req, res) => {
    let raw = "";
    req.on("data", (chunk) => {
      raw += chunk.toString();
    });
    req.on("end", () => {
      let body: any = raw;
      try {
        body = JSON.parse(raw);
      } catch {
        // leave raw body when a test sends non-JSON
      }
      const record: SseRequestRecord = { url: req.url || "", body };
      requests.push(record);
      Promise.resolve(handler(body, requests.length - 1, record))
        .then((reply) => {
          res.writeHead(reply.status ?? 200, {
            "content-type": "text/event-stream",
            "cache-control": "no-cache",
            connection: "close",
          });
          for (const event of reply.events ?? []) {
            res.write(event);
          }
          res.end();
        })
        .catch((err) => {
          res.statusCode = 500;
          res.end(String(err));
        });
    });
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => resolve());
  });
  const address = server.address();
  if (!address || typeof address === "string") {
    server.close();
    throw new Error("failed to bind SSE test server");
  }
  return {
    baseUrl: `http://127.0.0.1:${address.port}`,
    requests,
    close: () =>
      new Promise<void>((resolve) => {
        server.closeAllConnections?.();
        server.close(() => resolve());
      }),
  };
}

export function chatSseEvent(
  delta: Record<string, unknown>,
  finishReason: string | null = null,
): string {
  return `data: ${JSON.stringify({ choices: [{ delta, finish_reason: finishReason }] })}\n\n`;
}

export function chatSseDone(): string {
  return "data: [DONE]\n\n";
}

export function responsesSseEvent(
  type: string,
  payload: Record<string, unknown> = {},
): string {
  return `event: ${type}\ndata: ${JSON.stringify({ type, ...payload })}\n\n`;
}

export function chatToolCallSse(
  toolCallId: string,
  name: string,
  args: Record<string, unknown>,
): string[] {
  return [
    chatSseEvent({
      tool_calls: [
        {
          index: 0,
          id: toolCallId,
          type: "function",
          function: { name, arguments: JSON.stringify(args) },
        },
      ],
    }),
    chatSseEvent({}, "tool_calls"),
    chatSseDone(),
  ];
}
