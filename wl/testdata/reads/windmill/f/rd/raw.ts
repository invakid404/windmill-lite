//native
// Calls the job API of windmill-lite with the native realm's fetch: the
// raw read of f/app/db, the resource listing with a type and a page, the
// exists checks of f/app/db and of the variable f/app/none, and an update
// of the variable f/app/pw, which only the real Windmill holds. It returns
// each answer's status and body, beside client, the stock client's reads,
// and stock, its listing and state calls.
export async function main(client: unknown, stock: unknown) {
  const e = process.env;
  const base = `${e.BASE_URL}/api/w/${e.WM_WORKSPACE}`;
  const auth = { Authorization: `Bearer ${e.WM_TOKEN}` };
  const call = async (route: string, init: RequestInit = {}) => {
    const r = await fetch(`${base}/${route}`, { ...init, headers: { ...auth, "Content-Type": "application/json" } });
    return { status: r.status, body: await r.text() };
  };
  return {
    client,
    stock,
    raw: await call("resources/get_value/f/app/db"),
    list: await call("resources/list?resource_type=postgresql&page=2&per_page=1"),
    exists: await call("resources/exists/f/app/db"),
    noVariable: await call("variables/exists/f/app/none"),
    update: await call("variables/update/f/app/pw", { method: "POST", body: '{"value":"changed"}' }),
  };
}
