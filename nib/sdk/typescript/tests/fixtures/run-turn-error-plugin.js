"use strict";

const { serve } = require("../../dist/src/index.js");

const mode = process.env.RUN_TURN_FAIL_MODE || "sync";

const impl = {
  GetCapabilities() {
    return {
      harnessName: "run-turn-error-plugin",
      harnessVersion: "0.1.0",
      protocolVersion: 2,
    };
  },
  OpenSession(request) {
    return { sessionId: (request && request.sessionId) || "error-session", resumed: false };
  },
  RunTurn(call) {
    if (mode === "sync") {
      throw new Error("sync run turn boom");
    }
    return new Promise((_resolve, reject) => {
      call.on("data", (frame) => {
        if (frame && frame.startTurn) {
          setTimeout(() => reject(new Error("async run turn boom")), 10);
        }
      });
    });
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
