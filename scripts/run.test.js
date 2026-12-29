// Copyright (c) 2026 Lark Technologies Pte. Ltd.
// SPDX-License-Identifier: MIT

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

const launcher = fs.readFileSync(path.join(__dirname, "run.js"), "utf8");
const command = {
  file: "C:\\cli\\bin\\lark-cli.exe",
  argv: ["--content", "@input file.txt"],
  stdio: "inherit",
  windowsHide: true,
};

// Exercise the Windows launcher on any host without installing or running a binary.
function runWindows(source, hasBackup = false) {
  const calls = [];
  const modules = {
    path: path.win32,
    fs: {
      existsSync: (file) => !file.endsWith(".old") || hasBackup,
      rmSync() {},
    },
    child_process: {
      execFileSync(file, argv, options) {
        calls.push({ file, argv: [...argv], ...options });
      },
    },
  };
  vm.runInNewContext(source, {
    __dirname: "C:\\cli\\scripts",
    process: { platform: "win32", arch: "x64", argv: ["node", "run.js", ...command.argv] },
    require: (name) => modules[name],
  });
  return calls;
}

test("the Windows launcher hides the console and inherits stdio", () => {
  assert.deepEqual(runWindows(launcher), [command]);
});

test("the Windows recovery probe also runs without a visible console", () => {
  assert.deepEqual(runWindows(launcher, true), [
    {
      file: command.file,
      argv: ["--version"],
      stdio: "ignore",
      timeout: 10000,
      windowsHide: true,
    },
    command,
  ]);
});

test("the PR preview launcher hides the Windows console and inherits stdio", () => {
  const build = fs.readFileSync(path.join(__dirname, "build-pkg-pr-new.sh"), "utf8");
  const [, preview] = build.match(/<<'RUNJS'\r?\n([\s\S]*?)\r?\nRUNJS/);
  assert.deepEqual(runWindows(preview), [
    { ...command, file: "C:\\cli\\bin\\lark-cli-windows-amd64.exe" },
  ]);
});
