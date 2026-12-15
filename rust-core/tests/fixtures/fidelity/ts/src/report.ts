import { Ledger } from './ledger';
import { formatAmount } from './util';

export function header(): string {
  return 'balance: ';
}

export function render(l: Ledger): string {
  return header() + formatAmount(l.balance());
}
