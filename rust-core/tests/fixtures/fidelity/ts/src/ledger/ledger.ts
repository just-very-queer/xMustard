import { Entry, total } from './entry';

export class Ledger {
  private entries: Entry[] = [];

  add(e: Entry): void {
    this.entries.push(e);
  }

  balance(): number {
    return this.entries.reduce((acc, e) => acc + total(e), 0);
  }
}

export function newLedger(): Ledger {
  return new Ledger();
}
