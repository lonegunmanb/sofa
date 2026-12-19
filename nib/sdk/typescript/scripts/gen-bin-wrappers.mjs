import { chmodSync, mkdirSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const binDir = join(root, "bin");
mkdirSync(binDir, { recursive: true });

const posixLauncher = `#!/bin/sh
exec node "$(dirname "$0")/../dist/examples/echo-harness.js" "$@"
`;

const windowsLauncher = [
  "@echo off",
  "setlocal",
  'node "%~dp0..\\dist\\examples\\echo-harness.js" %*',
  "",
].join("\r\n");

const nodeLauncher = `#!/usr/bin/env node
"use strict";
require("../dist/examples/echo-harness.js").main();
`;

const posixPath = join(binDir, "nib-harness-echo");
const windowsPath = join(binDir, "nib-harness-echo.cmd");
const nodePath = join(binDir, "nib-harness-echo.js");

writeFileSync(posixPath, posixLauncher, { encoding: "utf8", mode: 0o755 });
chmodSync(posixPath, 0o755);
writeFileSync(windowsPath, windowsLauncher, "utf8");
writeFileSync(nodePath, nodeLauncher, { encoding: "utf8", mode: 0o755 });
chmodSync(nodePath, 0o755);

console.log(`generated ${posixPath}, ${windowsPath}, and ${nodePath}`);
