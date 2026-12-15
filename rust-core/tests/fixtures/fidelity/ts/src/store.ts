import { Ledger, newLedger } from './ledger/ledger';

export class Store {
  private books = new Map<string, Ledger>();

  save(name: string, l: Ledger): void {
    this.books.set(name, l);
  }

  lookup(name: string): Ledger {
    return this.books.get(name) ?? newLedger();
  }
}
