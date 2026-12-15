// Reads through the stock client, which sends each read to the job API of
// windmill-lite: the resource f/app/db twice, interpolated, and the
// variables f/app/plain and f/app/pw, a secret. It returns them with db,
// the $res:f/app/db argument that the worker resolved, and what its
// environment shows (env): how many entries it has, and whether any value
// holds s3cr3t, a part of every test's token, which no step may see. It
// never returns the environment itself. This directory is a codebase, so
// the build inlines the client from its node_modules, which the tests copy
// in.
import * as wmill from "windmill-client";

export async function main(db: unknown) {
  const first = await wmill.getResource("f/app/db");
  const again = await wmill.getResource("f/app/db");
  const plain = await wmill.getVariable("f/app/plain");
  const pw = await wmill.getVariable("f/app/pw");
  const env = Object.values(process.env);
  return { arg: db, first, again, plain, pw, env: { size: env.length, token: env.some((v) => v?.includes("s3cr3t")) } };
}
