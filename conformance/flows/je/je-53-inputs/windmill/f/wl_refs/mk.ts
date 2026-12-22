// Builds a value at run time; no reference is spelled in any expression that reads it.
export async function main(k: string) {
  const d = String.fromCharCode(36);
  const R = d + "res:f/wl_refs/r";
  const t: Record<string, any> = {
    res: R, var: d + "var:f/wl_refs/v", jsonvar: d + "jsonvar:f/wl_refs/j", enc: d + "encrypted:abcd",
    wm: d + "WM_FLOW_PATH", wmunk: d + "WM_NOPE", obj: { a: { b: R }, n: 1 }, arr: [1, R], arrobj: [{ v: R }],
    mid: "x " + R, bare: d + "res:", short: d + "res:x", upper: d + "RES:f/a/b", lead: " " + R, unk: d + "NAME",
    missing: d + "res:f/wl_refs/none", user: d + "res:u/admin/x", deep: { a: { b: { c: { d: { e: { f: R } } } } } },
    deeparr: [[[[R]]]], key: { [R]: 1 }, list: [R, R], mixed: ["ok", R, "ok2"], name: "r", path: "f/wl_refs/r",
    barevar: d + "var:", dollar: d, resnocolon: d + "res", other: d + "res:f/wl_refs/other", plain: "ok", plist: [1, 2],
    json: JSON.stringify({ a: R }), nl: R + "\n", dots: d + "res:f/wl_refs/../wl_refs/r", wmlow: d + "wm_flow_path",
  };
  return t[k];
}
