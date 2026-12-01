// A host-provided module that wraps the stock windmill-client, which the
// host contract lists. A spawned harness registers the bundle's copy of it
// when the process starts, outside every invocation, so the copy's client
// reads its base URL and token from the process's environment, once, as it
// loads. Its functions call through that client.
import * as wmill from "windmill-client";

/** Dispatches the script at path with args, and returns the job's id. */
export function dispatch(path: string, args: Record<string, unknown>): Promise<string> {
  return wmill.runScriptByPathAsync(path, args);
}

/** Reads the resource at path. */
export function resource(path: string): Promise<unknown> {
  return wmill.getResource(path);
}
