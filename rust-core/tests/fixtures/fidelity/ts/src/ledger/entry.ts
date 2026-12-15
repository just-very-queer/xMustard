export interface Entry {
  amount: number;
  fee: number;
}

export function total(e: Entry): number {
  return e.amount + e.fee;
}
