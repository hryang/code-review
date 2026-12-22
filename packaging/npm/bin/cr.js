#!/usr/bin/env node
"use strict";

const { spawnSync } = require("node:child_process");
const fs = require("node:fs");
const path = require("node:path");

const PLATFORM_MAP = {
  darwin: "darwin",
  linux: "linux",
  win32: "windows",
};

const ARCH_MAP = {
  x64: "amd64",
  arm64: "arm64",
};

function resolveBinaryPath() {
  const goos = PLATFORM_MAP[process.platform];
  const goarch = ARCH_MAP[process.arch];
  if (!goos || !goarch) {
    process.stderr.write(
      `cr: unsupported platform ${process.platform}/${process.arch}\n`
    );
    process.exit(1);
  }

  const exe = goos === "windows" ? "cr.exe" : "cr";
  const candidates = [
    process.env.CR_BINARY_PATH,
    path.join(__dirname, "..", "vendor", `${goos}_${goarch}`, exe),
    path.join(__dirname, exe),
  ].filter(Boolean);

  for (const candidate of candidates) {
    if (fs.existsSync(candidate)) {
      return candidate;
    }
  }

  process.stderr.write(
    `cr: static binary for ${goos}/${goarch} not bundled in this package.\n` +
      "Install it via:\n" +
      "  curl -fsSL https://raw.githubusercontent.com/hryang/code-review/main/scripts/install.sh | sh\n" +
      "or set CR_BINARY_PATH to the extracted cr executable.\n"
  );
  process.exit(1);
}

const bin = resolveBinaryPath();
const result = spawnSync(bin, process.argv.slice(2), { stdio: "inherit" });
if (result.error) {
  process.stderr.write(`cr: failed to execute ${bin}: ${result.error.message}\n`);
  process.exit(1);
}
process.exit(result.status === null ? 1 : result.status);
