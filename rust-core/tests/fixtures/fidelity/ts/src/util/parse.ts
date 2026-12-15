import { clamp } from './math';

export function parseAmount(s: string): number {
  const n = Number.parseInt(s, 10);
  return Number.isNaN(n) ? 0 : clamp(n);
}
