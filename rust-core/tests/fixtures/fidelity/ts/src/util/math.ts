export function clamp(n: number): number {
  return n < 0 ? 0 : n;
}

export function sum(...xs: number[]): number {
  return clamp(xs.reduce((a, b) => a + b, 0));
}
