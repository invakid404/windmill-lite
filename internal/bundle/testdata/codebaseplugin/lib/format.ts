// A module of the codebase that the host contract does not list: each
// bundle that imports it inlines its own copy.
export function label(plugin: string, tag: string, defined: string, asset: string): string {
  return [plugin, tag, defined, asset].join(":");
}
