export { Ledger as Book } from './ledger';
export { Store } from './store';
import { render } from './report';
import { Store } from './store';

export function serve(): string {
  return render(new Store().lookup('default'));
}
