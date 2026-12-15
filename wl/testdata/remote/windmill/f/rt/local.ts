// A root of the bundle, which a dispatch runs in windmill-lite.
export async function main(x: number) {
  return `local ${x}`;
}
