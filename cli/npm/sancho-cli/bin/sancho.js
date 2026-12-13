#!/usr/bin/env node
// Launcher for the sancho binary. npm installs the one platform package that matches this
// machine (optionalDependencies with "os" and "cpu"); this script runs its binary with the
// same arguments and standard streams, so the binary still sees whether stdout is a terminal
// or a pipe. No install scripts and no downloads at run time.
"use strict";

const { spawnSync } = require("node:child_process");
const path = require("node:path");

const pkg = `sancho-cli-${process.platform}-${process.arch}`;
const exe = process.platform === "win32" ? "sancho.exe" : "sancho";

let bin;
try {
  bin = path.join(path.dirname(require.resolve(`${pkg}/package.json`)), "bin", exe);
} catch {
  console.error(
    `Error: the sancho binary for ${process.platform}-${process.arch} is not installed (package ${pkg}).\n` +
      `Reinstall without --no-optional / --omit=optional, or check that your platform is supported:\n` +
      `macOS and Linux on x64 and arm64, Windows on x64 and arm64.`,
  );
  process.exit(1);
}

const res = spawnSync(bin, process.argv.slice(2), { stdio: "inherit", windowsHide: false });
if (res.error) {
  console.error(`Error: could not run ${bin}: ${res.error.message}`);
  process.exit(1);
}
if (res.signal) {
  process.kill(process.pid, res.signal);
}
process.exit(res.status ?? 1);
