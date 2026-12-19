"use strict";

const { serve } = require("../../dist/src/index.js");

const impl = {
  GetCapabilities() {
    console.log("APP_LOG_AFTER_HANDSHAKE");
    const cookieLeaked = Object.prototype.hasOwnProperty.call(
      process.env,
      "NIB_HARNESS_PLUGIN",
    );
    const pluginKeys = Object.keys(process.env).filter((key) => key.startsWith("PLUGIN_"));
    const sentinel = process.env.NIB_TEST_SENTINEL || "";
    return {
      harnessName: "instrumented-harness",
      harnessVersion: "0.1.0",
      protocolVersion: 2,
      supportedProviderTypes: [
        cookieLeaked ? "COOKIE_LEAK" : "COOKIE_SCRUBBED",
        `PLUGIN_KEYS:${pluginKeys.join(",")}`,
        `SENTINEL:${sentinel}`,
      ],
    };
  },
  OpenSession(request) {
    return { sessionId: (request && request.sessionId) || "instrumented-session", resumed: false };
  },
  RunTurn(call) {
    call.end();
  },
  AbortTurn() {
    return {};
  },
  ResumeSession() {
    return {};
  },
  ReadMCPResource() {
    return { contents: [] };
  },
  CloseSession() {
    return {};
  },
};

serve(impl, process.env)
  .then((handle) => handle.done)
  .then(() => process.exit(0))
  .catch((err) => {
    console.error(err && err.message ? err.message : String(err));
    process.exit(1);
  });
