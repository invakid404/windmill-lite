// A Bun host for the bundled-plugin host tests of
// cmd/windmill-lite/host_test.go. It runs the scenario that WL_SCENARIO
// names, prints one JSON line of what it saw, and exits.
//
//   - reconnect: connects on WL_BUNDLE, runs the flows f/app/plain_flow and
//     f/app/native_flow, whose steps fetch WL_URL and return the header
//     x-plugin-wrap, and closes. With WL_HOST_WRAP=1 the host then wraps
//     globalThis.fetch itself, setting that header. It connects again, in
//     the same process, on WL_BUNDLE2 and runs both flows again.
//   - connect: connects on WL_BUNDLE and reports whether connect() resolved,
//     or the HostError's code and message. WL_ENGINE_FLAGS, split at
//     spaces, are its engineFlags, such as a -digest pin.
//   - overlap: connects on WL_BUNDLE (A) and, while A's check of the bundle
//     runs, again on the same bundle path, which then holds the manifest
//     and plugin of WL_RELEASE_B (B). Shell wrappers around WL_ENGINE time
//     the two: A's check swaps B's files in, waits until B has checked or
//     been refused, and swaps A's back; B's check waits until A's plugin
//     has run (WL_SIG holds the signal files). It reports B's outcome and
//     the result of f/app/facade_flow on A afterwards.
//   - releases: copies the bundle WL_RELEASE_A to WL_DIR, connects, runs
//     f/app/plain_flow and keeps its warnings, and closes; then replaces
//     WL_DIR with the bundle WL_RELEASE_B and connects again, in the same
//     process, reporting its warnings or the HostError's code and message.
//   - run-data: connects on WL_BUNDLE, whose plugin records what its around
//     wrapper of f/app/plain_flow reads as wl.run.data in
//     globalThis.wlRunData, by run, and answers f/app/facade_flow with an
//     intercept hook that returns what it reads. It runs plain_flow three
//     times at once, with the data {tenant: "a"}, {tenant: "b"} and none,
//     then facade_flow with {tenant: "c"}, then f/app/nest_flow with
//     {tenant: "d"}, whose hook submits a run through the host it finds as
//     globalThis.wlHost, and reports what each read and how many runs' data
//     the host holds once every run has settled.
//   - run-end-answer: connects on WL_BUNDLE, whose plugin's onRunEnd
//     answers by its run's data, and runs f/app/data_flow four times: with
//     the data {tenant: "a"}; with {tenant: "b"} and a deadline that has
//     passed; with {mode: "null"}; and with {mode: "warnings"}. It reports
//     each run's status, whether its result has an answer, the answer, null
//     for none, and its warnings.
//   - host-module: imports WL_SCOPE, the host's own instance of the
//     host-provided module ../lib/scope.ts, whose byRun map holds a value
//     for each run, and connects on WL_BUNDLE with it in hostModules and no
//     plugin option. It runs f/app/flow 16 times at once, with the tags
//     run-0 to run-15, and reports each run's status and result, and the
//     value that the host's instance holds for the run.
//   - parts: connects on WL_BUNDLE, a bundle with parts, with the part
//     WL_PART. It gives the host's instance of the host-provided module
//     f/app/ctx.ts, which the part ingest lists, and, for the part report,
//     which uses no plugin of the bundle's, a plugin option that provides
//     countRecords. It runs WL_FLOW, then WL_OTHER, a root of another part,
//     and f/app/none, which names no root, and connects again, in the same
//     process, with the part WL_PART2. It reports the flow's result, the
//     two refusals and the second connect()'s outcome.
//   - part-refusals: connects on WL_BUNDLE, a bundle with parts, with no
//     part, with an unknown part, with a part that is not a string, with
//     the part ingest and a plugin option, with the part ingest and engine
//     flags that set the part notify, in each of the four spellings, and
//     with the part notify and the module f/app/ctx.ts, which notify does
//     not list; and on WL_PLAIN, a bundle without parts, with a part. It
//     reports each HostError's code and message, and whether the plugin
//     module loaded.
//   - part-dirs: serves the part notify of WL_BUNDLE, a bundle with parts,
//     and runs f/app/notify, three times in one process. It holds the
//     part's setup on globalThis.wlPushGate, and connects twice at once:
//     through options whose bundle is WL_BUNDLE at its first read and
//     WL_PLAIN, a bundle without parts, at every later one; and from a
//     second copy of this SDK on a copy of the bundle in another
//     directory. Once the engine has checked the bundle for both, it
//     records what the plugin module has recorded, opens the gate, and
//     runs on both; then it connects again on the copy. It reports how
//     often the bundle option was read, the checks before the gate
//     opened, each run's status, the first run's result, and what the
//     plugin module recorded while held and at the end.
//   - legacy-check: what a host SDK of an earlier release does before it
//     loads a bundle's own plugin: the engine's check of WL_BUNDLE, a
//     bundle with parts, with the part WL_PART among the host command's
//     flags, and without -host-parts unless WL_HOST_PARTS is set; on its
//     success, the import of the bundle's plugin module, for any part. It
//     reports the check's exit code and output, and what the plugin module
//     recorded.
//
// Environment: WL_ENGINE (the engine binary) and the scenario's variables.

import { chmodSync, cpSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { connect, HostError } from "../../../../harnesses/bun/host/index.ts";

const env = process.env;
const args = { url: env.WL_URL ?? "http://127.0.0.1:9" };
type Host = Awaited<ReturnType<typeof connect>>;

const open = (bundle: string) =>
  connect({ engine: env.WL_ENGINE!, bundle, workdir: process.cwd(), engineFlags: env.WL_ENGINE_FLAGS ? env.WL_ENGINE_FLAGS.split(" ") : undefined });

async function result(host: Host, flow: string) {
  const r = await host.run(flow, args);
  return r.status === "success" ? r.result : { status: r.status, result: r.result };
}

// connect()'s outcome: the host, or the HostError's code and message.
async function attempt(bundle: string): Promise<Host | { code: string; message: string }> {
  try {
    return await open(bundle);
  } catch (e) {
    if (e instanceof HostError) return { code: e.code, message: e.message };
    throw e;
  }
}

let report: unknown;
switch (env.WL_SCENARIO) {
  case "reconnect": {
    const first = await open(env.WL_BUNDLE!);
    const plain = await result(first, "f/app/plain_flow");
    const native = await result(first, "f/app/native_flow");
    await first.close();
    if (env.WL_HOST_WRAP === "1") {
      const inner = globalThis.fetch;
      globalThis.fetch = Object.assign((input: RequestInfo | URL, init?: RequestInit) => {
        const req = new Request(input, init);
        req.headers.set("x-plugin-wrap", "host");
        return inner(req);
      }, inner);
    }
    const second = await open(env.WL_BUNDLE2!);
    const plainAgain = await result(second, "f/app/plain_flow");
    const nativeAgain = await result(second, "f/app/native_flow");
    await second.close();
    report = { plain, native, plainAgain, nativeAgain };
    break;
  }
  case "connect": {
    const got = await attempt(env.WL_BUNDLE!);
    if ("code" in got) report = got;
    else {
      await got.close();
      report = { connected: true };
    }
    break;
  }
  case "overlap": {
    const dir = env.WL_BUNDLE!;
    const sig = env.WL_SIG!;
    // A bounded wait for a signal file: 5 s at most.
    const wait = (test: string) => `i=0; while ${test} && [ $i -lt 250 ]; do sleep 0.02; i=$((i+1)); done`;
    const plugin = "plugins/f/app/plugin.mjs";
    const swapA = [
      `mkdir -p "$WL_SIG/a"; cp "$WL_BUNDLE/manifest.json" "$WL_SIG/a/manifest.json"; cp "$WL_BUNDLE/${plugin}" "$WL_SIG/a/plugin.mjs"`,
      `cp "$WL_RELEASE_B/manifest.json" "$WL_BUNDLE/manifest.json"; cp "$WL_RELEASE_B/${plugin}" "$WL_BUNDLE/${plugin}"; touch "$WL_SIG/swapped"`,
      wait(`[ ! -e "$WL_SIG/b-checked" ] && [ ! -e "$WL_SIG/b-done" ]`),
      `cp "$WL_SIG/a/manifest.json" "$WL_BUNDLE/manifest.json"; cp "$WL_SIG/a/plugin.mjs" "$WL_BUNDLE/${plugin}"`,
    ].join("; ");
    const checkB = `"$@"; s=$?; touch "$WL_SIG/b-checked"; ${wait(`[ ! -e "$WL_SIG/a-loaded" ]`)}; exit $s`;
    const wrapped = (check: string) => ({
      engine: "/bin/sh",
      engineArgs: ["-c", `if [ "$3" = "-check-bundle" ]; then ${check}; fi; exec "$@"`, "sh", env.WL_ENGINE!],
      bundle: dir,
      workdir: process.cwd(),
    });
    const a = connect(wrapped(swapA));
    while (!existsSync(sig + "/swapped")) await Bun.sleep(5);
    let b: unknown;
    try {
      const other = await connect(wrapped(checkB));
      await other.close();
      b = { connected: true };
    } catch (e) {
      if (!(e instanceof HostError)) throw e;
      b = { code: e.code, message: e.message };
    }
    writeFileSync(sig + "/b-done", "");
    const host = await a;
    const r = await host.run("f/app/facade_flow", {});
    await host.close();
    report = { b, facade: { status: r.status, result: r.result } };
    break;
  }
  case "releases": {
    const dir = env.WL_DIR!;
    cpSync(env.WL_RELEASE_A!, dir, { recursive: true });
    const first = await open(dir);
    const r = await first.run("f/app/plain_flow", args);
    await first.close();
    rmSync(dir, { recursive: true });
    cpSync(env.WL_RELEASE_B!, dir, { recursive: true });
    const got = await attempt(dir);
    let second: unknown = got;
    if (!("code" in got)) {
      second = { warnings: (await got.run("f/app/plain_flow", args)).warnings };
      await got.close();
    }
    report = { first: r.warnings, second };
    break;
  }
  case "run-data": {
    const host = await open(env.WL_BUNDLE!);
    (globalThis as any).wlHost = host;
    const settled: Promise<void>[] = [];
    const run = (flow: string, data?: unknown) => {
      let onSettled!: () => void;
      settled.push(new Promise<void>((r) => (onSettled = r)));
      return host.run(flow, args, data === undefined ? { onSettled } : { data, onSettled });
    };
    const plain = await Promise.all([run("f/app/plain_flow", { tenant: "a" }), run("f/app/plain_flow", { tenant: "b" }), run("f/app/plain_flow")]);
    const hook = await run("f/app/facade_flow", { tenant: "c" });
    const nest = await run("f/app/nest_flow", { tenant: "d" });
    await Promise.all(settled);
    const seen = (globalThis as any).wlRunData as Map<string, unknown>;
    report = {
      around: plain.map((r) => seen.get(r.id) ?? null),
      statuses: [...plain, hook, nest].map((r) => r.status),
      hook: hook.result,
      nest: nest.result,
      held: host.health().runs_held,
    };
    await host.close();
    break;
  }
  case "run-end-answer": {
    const host = await open(env.WL_BUNDLE!);
    const runs = [
      await host.run("f/app/data_flow", {}, { data: { tenant: "a" } }),
      await host.run("f/app/data_flow", {}, { data: { tenant: "b" }, deadlineMs: 0 }),
      await host.run("f/app/data_flow", {}, { data: { mode: "null" } }),
      await host.run("f/app/data_flow", {}, { data: { mode: "warnings" } }),
    ];
    report = runs.map((r) => ({ status: r.status, has: "answer" in r, answer: r.answer ?? null, warnings: r.warnings }));
    await host.close();
    break;
  }
  case "host-module": {
    const scope = (await import(env.WL_SCOPE!)) as { byRun: Map<string, string> };
    const host = await connect({
      engine: env.WL_ENGINE!,
      bundle: env.WL_BUNDLE!,
      workdir: process.cwd(),
      hostModules: { "../lib/scope.ts": scope },
    });
    const runs = await Promise.all(Array.from({ length: 16 }, (_, i) => host.run("f/app/flow", { tag: `run-${i}` })));
    report = runs.map((r) => ({ status: r.status, result: r.result, host: scope.byRun.get(r.id) ?? null }));
    await host.close();
    break;
  }
  case "parts": {
    const part = env.WL_PART!;
    const partOpen = (p: string) =>
      connect({
        engine: env.WL_ENGINE!,
        bundle: env.WL_BUNDLE!,
        workdir: process.cwd(),
        part: p,
        hostModules: p === "ingest" ? { "f/app/ctx.ts": { ctx: { part: "host" } } } : undefined,
        plugin: p === "report" ? { providers: { countRecords: () => ({ result: { n: 7 } }) } } : undefined,
      });
    const refusal = async (p: Promise<unknown>) => {
      try {
        await p;
        return null;
      } catch (e) {
        if (!(e instanceof HostError)) throw e;
        return { code: e.code, message: e.message };
      }
    };
    const host = await partOpen(part);
    const r = await host.run(env.WL_FLOW!, {});
    const other = await refusal(host.run(env.WL_OTHER!, {}));
    const none = await refusal(host.run("f/app/none", {}));
    await host.close();
    const second = await refusal(partOpen(env.WL_PART2!).then((h) => h.close()));
    report = { status: r.status, result: r.result, warnings: r.warnings.map((w) => w.code), other, none, second };
    break;
  }
  case "part-refusals": {
    const attemptWith = async (bundle: string, extra: Record<string, unknown>) => {
      try {
        const h = await connect({ engine: env.WL_ENGINE!, bundle, workdir: process.cwd(), ...extra } as Parameters<typeof connect>[0]);
        await h.close();
        return { connected: true };
      } catch (e) {
        if (!(e instanceof HostError)) throw e;
        return { code: e.code, message: e.message };
      }
    };
    report = {
      none: await attemptWith(env.WL_BUNDLE!, {}),
      unknown: await attemptWith(env.WL_BUNDLE!, { part: "other" }),
      number: await attemptWith(env.WL_BUNDLE!, { part: 5 }),
      plugin: await attemptWith(env.WL_BUNDLE!, { part: "ingest", plugin: {} }),
      plain: await attemptWith(env.WL_PLAIN!, { part: "ingest" }),
      flags: [
        await attemptWith(env.WL_BUNDLE!, { part: "ingest", engineFlags: ["-part", "notify"] }),
        await attemptWith(env.WL_BUNDLE!, { part: "ingest", engineFlags: ["-part=notify"] }),
        await attemptWith(env.WL_BUNDLE!, { part: "ingest", engineFlags: ["--part", "notify"] }),
        await attemptWith(env.WL_BUNDLE!, { part: "ingest", engineFlags: ["--part=notify"] }),
      ],
      module: await attemptWith(env.WL_BUNDLE!, { part: "notify", hostModules: { "f/app/ctx.ts": {} } }),
      loads: (globalThis as any).wlPluginLoads ?? [],
    };
    break;
  }
  case "part-dirs": {
    const g = globalThis as any;
    const workdir = process.cwd();
    const scratch = mkdtempSync(join(tmpdir(), "wl-part-dirs-"));
    const copy = join(scratch, "bundle");
    cpSync(env.WL_BUNDLE!, copy, { recursive: true });
    // The engine, wrapped to count the checks of the bundle that end.
    const checks = join(scratch, "checks");
    const engine = join(scratch, "engine");
    writeFileSync(
      engine,
      `#!/bin/sh\ncase "$2" in -check-bundle) '${env.WL_ENGINE}' "$@"; c=$?; echo done >> '${checks}'; exit $c;; esac\nexec '${env.WL_ENGINE}' "$@"\n`,
    );
    chmodSync(engine, 0o755);
    const checked = () => (existsSync(checks) ? readFileSync(checks, "utf8").split("\n").filter(Boolean).length : 0);
    // Another instance of the SDK's module, as a second install gives.
    const sdk2 = (await import("../../../../harnesses/bun/host/index.ts?copy")) as typeof import("../../../../harnesses/bun/host/index.ts");
    let reads = 0;
    const changing = {
      engine,
      workdir,
      part: "notify",
      get bundle() {
        return reads++ === 0 ? env.WL_BUNDLE! : env.WL_PLAIN!;
      },
    };
    const statuses: string[] = [];
    const runOn = async (h: Host) => {
      const r = await h.run("f/app/notify", {});
      statuses.push(r.status);
      await h.close();
      return r.result;
    };
    // The part's setup waits for the gate.
    let open!: () => void;
    g.wlPushGate = new Promise<void>((r) => (open = r));
    const pending = [connect(changing), sdk2.connect({ engine, bundle: copy, workdir, part: "notify" })];
    // Both connects have passed the engine's check, after which each
    // would load the plugin, and the factory has been called.
    for (let i = 0; i < 600 && (checked() < 2 || !(g.wlPluginLoads ?? []).includes("push")); i++) await Bun.sleep(50);
    await Bun.sleep(500);
    const checks2 = checked();
    const held = [...(g.wlPluginLoads ?? [])];
    open();
    const [a, b] = await Promise.all(pending);
    const first = await runOn(a);
    await runOn(b);
    await runOn(await connect({ engine, bundle: copy, workdir, part: "notify" }));
    rmSync(scratch, { recursive: true, force: true });
    report = { reads, checks: checks2, statuses, first, held, loads: g.wlPluginLoads ?? [] };
    break;
  }
  case "legacy-check": {
    const bundle = env.WL_BUNDLE!;
    const manifest = readFileSync(join(bundle, "manifest.json"));
    const digest = "sha256:" + new Bun.CryptoHasher("sha256").update(manifest).digest("hex");
    const flags = ["--bundle", bundle, "--workdir", process.cwd(), "--kill-after", "30000ms", "-part", env.WL_PART!, ...(env.WL_HOST_PARTS ? ["-host-parts"] : [])];
    const check = Bun.spawnSync([env.WL_ENGINE!, "host", "-check-bundle", digest, ...flags], { stdout: "ignore", stderr: "pipe" });
    if (check.exitCode === 0) await import(join(bundle, JSON.parse(manifest.toString()).plugin.file));
    report = { code: check.exitCode, stderr: check.stderr.toString(), loads: (globalThis as any).wlPluginLoads ?? [] };
    break;
  }
  default:
    throw new Error(`unknown scenario ${env.WL_SCENARIO}`);
}
console.log(JSON.stringify(report));
