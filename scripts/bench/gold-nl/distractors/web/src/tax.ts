// applyTax adds sales tax at the given rate to a subtotal in cents.
export function applyTax(subtotalCents: number, ratePercent: number): number {
  return Math.round(subtotalCents * (1 + ratePercent / 100));
}
