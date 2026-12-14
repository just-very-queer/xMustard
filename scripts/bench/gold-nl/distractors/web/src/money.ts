// parseCents reads a string such as "12.34" back into whole cents.
export function parseCents(text: string): number {
  const value = Number.parseFloat(text.replace(/[^0-9.]/g, ""));
  return Number.isNaN(value) ? 0 : Math.round(value * 100);
}
