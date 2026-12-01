// A step that the build helper builds with Bun, not a codebase step. It
// returns what it reads of each name through the bun module's env, which
// the build does not rewrite, through Bun.env and import.meta.env, which
// it does, and through process.env: each value as its SHA-256, or null.
import { createHash } from "node:crypto";
import { env as bunModuleEnv } from "bun";

const NAMES = ["BASE_INTERNAL_URL", "WM_TOKEN", "WM_WORKSPACE", "WL_TEST_PLAIN"];
const hash = (v: string | undefined) => (v === undefined ? null : createHash("sha256").update(v).digest("hex"));
const pick = (read: (n: string) => string | undefined) => Object.fromEntries(NAMES.map((n) => [n, hash(read(n))]));

export async function main() {
  return {
    bunModuleEnv: pick((n) => bunModuleEnv[n]),
    bunEnv: pick((n) => Bun.env[n]),
    importMetaEnv: pick((n) => import.meta.env[n]),
    get: pick((n) => process.env[n]),
  };
}
