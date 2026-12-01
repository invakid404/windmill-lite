//native
// A native step: its realm's process.env holds its invocation's variables
// and the platform facade's origin as both base URLs, never the process's
// environment. It returns what it reads, WM_TOKEN as its SHA-256, and
// the web classes of its realm that do not inherit as in V8: none, as
// in a realm of a process without process-only variables.
export async function main() {
  const e = process.env;
  const digest = async (v: string | undefined) =>
    v === undefined
      ? null
      : Array.from(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(v))), (b) => b.toString(16).padStart(2, "0")).join("");
  const parents: [string, { prototype: object }, { prototype: object }][] = [
    ["CustomEvent < Event", CustomEvent, Event],
    ["MessageEvent < Event", MessageEvent, Event],
    ["ErrorEvent < Event", ErrorEvent, Event],
    ["CloseEvent < Event", CloseEvent, Event],
    ["AbortSignal < EventTarget", AbortSignal, EventTarget],
    ["MessagePort < EventTarget", MessagePort, EventTarget],
    ["File < Blob", File, Blob],
  ];
  const notInheriting = parents.filter(([, c, p]) => !p.prototype.isPrototypeOf(c.prototype)).map(([n]) => n);
  const { port1, port2 } = new MessageChannel();
  if (!(port1 instanceof EventTarget)) notInheriting.push("a MessagePort is no EventTarget");
  port1.close();
  port2.close();
  return {
    notInheriting: notInheriting.join(", "),
    BASE_INTERNAL_URL: e.BASE_INTERNAL_URL ?? null,
    BASE_URL: e.BASE_URL ?? null,
    WM_WORKSPACE: e.WM_WORKSPACE ?? null,
    WM_TOKEN: await digest(e.WM_TOKEN),
    WL_TEST_PLAIN: e.WL_TEST_PLAIN ?? null,
  };
}
