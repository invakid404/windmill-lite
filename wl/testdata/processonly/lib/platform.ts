// A host-provided module that wraps the stock windmill-client, which the
// host contract lists. A spawned harness registers the bundle's copy of it
// when the process starts, outside every invocation, so the copy's client
// reads its base URL and token from the process's environment, once, as it
// loads. Its functions call through that client. It also keeps the two
// Worker constructors as it found them when it loaded, before the welcome,
// and starts workers with them (earlyWorkers).
import { Worker as LoadedNodeWorker } from "node:worker_threads";
import * as wmill from "windmill-client";

const LoadedWebWorker = globalThis.Worker;

/** What a web Worker and a worker_threads Worker, made with the
 * constructors this module kept at load and given no env, post from
 * file. */
export async function earlyWorkers(file: string): Promise<{ web: unknown; node: unknown }> {
  const web = await new Promise((resolve, reject) => {
    const w = new LoadedWebWorker(new URL(`file://${file}`).href);
    w.onmessage = (e) => (resolve(e.data), w.terminate());
    w.onerror = reject;
  });
  const node = await new Promise((resolve, reject) => {
    const w = new LoadedNodeWorker(file);
    w.once("message", (m) => (resolve(m), w.terminate()));
    w.once("error", reject);
  });
  return { web, node };
}

/** Dispatches the script at path with args, and returns the job's id. */
export function dispatch(path: string, args: Record<string, unknown>): Promise<string> {
  return wmill.runScriptByPathAsync(path, args);
}

/** Reads the resource at path. */
export function resource(path: string): Promise<unknown> {
  return wmill.getResource(path);
}
