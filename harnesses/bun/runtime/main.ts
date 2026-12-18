// Entry point of the Bun harness runtime:
//
//   bun harnesses/bun/runtime/main.ts --bundle <dir> [--plugin <module>] [--umask <octal>] [--process-only]
//     [--part <name>] [--plugin-part <name>]
//
// The engine spawns it with one end of a socketpair as file descriptor 3,
// which carries every protocol frame (ADR 0004); stdout and stderr stay
// free for output no invocation owns. With --umask, the harness sets that
// umask before it reads the bundle, so the files that it and its steps
// create get it; without, it keeps the umask that it inherits. With
// --process-only, which the engine passes to a process that has
// process-only variables, the hello offers the process_only capability.
// --part names the part of a bundle with parts (ADR 0014) that the process
// serves: it registers that part's host-provided modules alone, and its
// hello names the part. With --plugin-part, the plugin is a module of
// parts, and the process calls that part's function alone; it must be the
// plugin part that the manifest gives the part, checked before anything
// is imported. Without it, --plugin must not be the bundle's own plugin
// module, which no part's process loads but as a plugin part.

import { readFileSync, statSync, writeSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";
import { exitProcess } from "./context.ts";
import { loadPlugin } from "./plugin.ts";
import { extractAssets, registerHostModules, Runtime } from "./runtime.ts";

const EXIT_STARTUP = 4;

function fail(message: string): never {
  process.stderr.write(`windmill-lite harness: ${message}\n`);
  exitProcess(EXIT_STARTUP);
}

// The refusal's text predates --process-only, which is optional and which
// only the engine passes, so the text stays as it was.
const USAGE = "usage: main.ts --bundle <dir> [--plugin <module>] [--umask <octal>]";
const args = process.argv.slice(2);
const umaskAt = args.indexOf("--umask");
if (umaskAt >= 0) {
  const mask = args[umaskAt + 1];
  if (mask === undefined || !/^[0-7]{1,4}$/.test(mask) || parseInt(mask, 8) > 0o777) fail(USAGE);
  process.umask(parseInt(mask, 8));
}
const at = args.indexOf("--bundle");
if (at < 0 || at + 1 >= args.length) fail(USAGE);
const bundleDir = args[at + 1];
const pluginAt = args.indexOf("--plugin");
if (pluginAt >= 0 && pluginAt + 1 >= args.length) fail(USAGE);
const pluginPath = pluginAt >= 0 ? args[pluginAt + 1] : undefined;
function named(flag: string): string | undefined {
  const i = args.indexOf(flag);
  if (i < 0) return undefined;
  if (i + 1 >= args.length) fail(USAGE);
  return args[i + 1];
}
const part = named("--part");
const pluginPart = named("--plugin-part");

// The bundle digest is the SHA-256 of the bundle's manifest.json
// (ADR 0010); the engine rejects a harness that loaded another bundle.
let manifest: Uint8Array;
try {
  manifest = await Bun.file(join(bundleDir, "manifest.json")).bytes();
} catch (e) {
  fail(`cannot read the bundle manifest: ${(e as Error).message}`);
}
const bundleDigest = "sha256:" + new Bun.CryptoHasher("sha256").update(manifest).digest("hex");
let manifestJSON: {
  parts?: Record<string, { plugin_part?: unknown } | null> | null;
  plugin?: { file?: unknown } | null;
  files?: Record<string, unknown> | null;
};
try {
  manifestJSON = JSON.parse(new TextDecoder().decode(manifest));
} catch (e) {
  fail(`cannot read the bundle manifest: ${(e as Error).message}`);
}
if (pluginPart !== undefined) {
  // The plugin part is the selected part's, as the manifest gives it.
  const entry = part === undefined ? undefined : manifestJSON.parts?.[part];
  const named = entry?.plugin_part;
  if (named !== pluginPart) {
    fail(`--plugin-part ${pluginPart} is not the plugin part of the selected part${part === undefined ? "" : ` ${part}`}, which is ${typeof named === "string" && named !== "" ? named : "none"}`);
  }
}
const ownPlugin = manifestJSON.plugin?.file;
if (manifestJSON.parts != null && pluginPath !== undefined && pluginPart === undefined && typeof ownPlugin === "string") {
  // A process that serves no plugin part never loads the bundle's own
  // plugin module, under any path: its top level would run before the
  // plugin of parts is refused. The same file, through a link or not, or
  // a file of the same bytes, is that module.
  let given, data;
  try {
    given = statSync(pluginPath);
    data = readFileSync(pluginPath);
  } catch (e) {
    fail(`cannot check the host plugin ${pluginPath} against the bundle's own: ${(e as Error).message}`);
  }
  const own = statSync(join(bundleDir, ownPlugin), { throwIfNoEntry: false });
  const digest = "sha256:" + new Bun.CryptoHasher("sha256").update(data).digest("hex");
  if ((own !== undefined && own.dev === given.dev && own.ino === given.ino) || digest === manifestJSON.files?.[ownPlugin]) {
    fail(`--plugin ${pluginPath} is the bundle's own host plugin, which the process loads only with --plugin-part`);
  }
}

let socket: { write(b: Uint8Array): number; flush(): void; end(): void } | undefined;
let started = false;
const pending: Uint8Array[] = [];
let markClosed: () => void;
const closed = new Promise<void>((resolve) => (markClosed = resolve));

// The runtime installs every process-wide hook when it is made (the
// environment view, the process scope, fetch, the process-level handlers,
// the process.exit interception), before any module of the bundle loads:
// a host-provided module that captures the process scope at load finds
// it. It sends nothing before start().
const runtime = new Runtime({
  bundleDir,
  bundleDigest,
  part,
  processOnly: args.includes("--process-only"),
  transport: {
    write: (b) => socket!.write(b),
    // A fresh process ends synchronously once its last frames are on the
    // socket: they go straight to file descriptor 3, which the socket
    // shares, after what the socket already took (a Bun socket keeps no
    // buffer of its own). A socket that is full is waited for.
    writeSync: (b) => {
      const deadline = Date.now() + 30_000;
      for (let off = 0; off < b.length; ) {
        try {
          off += writeSync(3, b, off, b.length - off);
        } catch (e) {
          if ((e as { code?: string }).code !== "EAGAIN" || Date.now() > deadline) throw e;
          Bun.sleepSync(1);
        }
      }
    },
    end: () => {
      socket!.flush();
      socket!.end();
    },
  },
  // A write counts bytes the socket accepted, which it may still hold in
  // its own buffer, so the process exits only once the socket has closed
  // (or a second later): otherwise the last frame, such as bye, is lost.
  // It exits through the real process.exit: this may run in an
  // invocation's context, where process.exit is intercepted (D11).
  exit: (code) => {
    Promise.race([closed, Bun.sleep(1000)]).then(() => exitProcess(code));
  },
});

// The bundle's codebase assets are extracted into the working directory
// before any module loads (WR-50, D10).
try {
  extractAssets(bundleDir, process.cwd());
} catch (e) {
  fail(`cannot extract the bundle's assets: ${(e as Error).message}`);
}

// The bundle's copies of its host-provided modules are registered before
// any step loads, so each shim finds its module (D12), and before the
// harness greets the engine: a harness whose modules fail to load never
// says hello.
try {
  await registerHostModules(bundleDir, manifestJSON, part);
} catch (e) {
  fail(`cannot register the bundle's host-provided modules: ${(e as Error).message}`);
}

// The host plugin the engine named (ADR 0008), loaded once the
// runtime's process-wide hooks are in place and before the harness greets
// the engine: the harness's hello carries the plugin's declaration.
if (pluginPath !== undefined) {
  try {
    runtime.usePlugin(await loadPlugin(pathToFileURL(pluginPath).href, pluginPart));
  } catch (e) {
    fail(`cannot load the host plugin ${pluginPath}: ${(e as Error).message}`);
  }
}

// Bun.connect takes a file descriptor (Bun.FdSocketOptions), but its
// declared overloads list only TCP and Unix socket options.
socket = await Bun.connect({
  fd: 3,
  socket: {
    data(_s, data) {
      if (started) runtime.onData(data);
      else pending.push(new Uint8Array(data));
    },
    drain() {
      runtime.onDrain();
    },
    end() {
      runtime.onClose();
    },
    close() {
      markClosed();
      runtime.onClose();
    },
    error(_s, e) {
      process.stderr.write(`windmill-lite harness: socket error: ${e.message}\n`);
      runtime.onClose();
    },
  },
} satisfies Bun.FdSocketOptions as unknown as Bun.UnixSocketOptions);

runtime.start();
started = true;
for (const d of pending.splice(0)) runtime.onData(d);
