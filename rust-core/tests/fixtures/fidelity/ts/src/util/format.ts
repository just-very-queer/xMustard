export function formatAmount(n: number): string {
  return `${Math.floor(n / 100)}.${pad(n % 100)}`;
}

function pad(n: number): string {
  return n < 10 ? `0${n}` : `${n}`;
}
