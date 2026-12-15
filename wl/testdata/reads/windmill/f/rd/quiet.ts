// Takes db, a resource whose password must stay out of every trace, and
// returns the hosts it was given before (prev) and its own, never the
// password. With fail, it fails with an error that names the password.
export async function main(db: { host: string; password: string }, fail = false, prev: string[] = []) {
  if (fail) throw new Error(`cannot reach ${db.host} with ${db.password}`);
  return { hosts: [...prev, db.host] };
}
