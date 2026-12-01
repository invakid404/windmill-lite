//native
// A native step: its realm's process.env holds its invocation's variables
// and the platform facade's origin as both base URLs, never the process's
// environment. It returns what it reads, WM_TOKEN as its SHA-256.
export async function main() {
  const e = process.env;
  const digest = async (v: string | undefined) =>
    v === undefined
      ? null
      : Array.from(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(v))), (b) => b.toString(16).padStart(2, "0")).join("");
  return {
    BASE_INTERNAL_URL: e.BASE_INTERNAL_URL ?? null,
    BASE_URL: e.BASE_URL ?? null,
    WM_WORKSPACE: e.WM_WORKSPACE ?? null,
    WM_TOKEN: await digest(e.WM_TOKEN),
    WL_TEST_PLAIN: e.WL_TEST_PLAIN ?? null,
  };
}
