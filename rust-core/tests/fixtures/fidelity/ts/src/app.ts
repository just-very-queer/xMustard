import { parseAmount } from './util';
import { newLedger } from './ledger/ledger';
import { serve } from './api';

export function main(): string {
  const l = newLedger();
  l.add({ amount: parseAmount('12'), fee: 0 });
  return serve();
}
