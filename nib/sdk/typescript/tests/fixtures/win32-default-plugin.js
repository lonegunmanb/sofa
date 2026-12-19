"use strict";

// Simulates a Windows host launch with go-plugin's default MinPort/MaxPort=0
// so the SDK must select a loopback TCP listener instead of a filesystem
// Unix socket path.
Object.defineProperty(process, "platform", { value: "win32", configurable: true });

require("../../dist/examples/echo-harness.js")
  .main()
  .catch((err) => {
    console.error(err && err.message ? err.message : String(err));
    process.exit(1);
  });
