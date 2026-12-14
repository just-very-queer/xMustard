import { formatCurrency } from "./format";
import { Cart, cartTotal } from "./checkout";

// invoiceLine is the closing line printed on an invoice.
export function invoiceLine(cart: Cart): string {
  return "Total due: " + formatCurrency(cartTotal(cart));
}
