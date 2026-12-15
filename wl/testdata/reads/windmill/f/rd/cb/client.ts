// Calls the stock client's own helpers for what windmill-lite passes to
// the real Windmill or keeps local: the generated listing of the resources
// of type postgresql, page 2 of 1 each; setState of f/app/fresh, which no
// source holds, so its exists check answers false and the state is created
// locally, then read back; and setState of f/app/db, which only the real
// Windmill holds, so its exists check answers true and the update, which
// stays local, fails. This directory is a codebase, so the build inlines
// the client from its node_modules, which the tests copy in.
import * as wmill from "windmill-client";

export async function main() {
  const list = await wmill.ResourceService.listResource({
    workspace: process.env.WM_WORKSPACE!,
    resourceType: "postgresql",
    page: 2,
    perPage: 1,
  });
  await wmill.setState(1, "f/app/fresh");
  const fresh = await wmill.getState("f/app/fresh");
  let heldRemotely = "no error";
  try {
    await wmill.setState(2, "f/app/db");
  } catch (e) {
    heldRemotely = e instanceof Error ? e.name : "error";
  }
  return { list, fresh, heldRemotely };
}
