import { debounce } from "./debounce";

// onSearchInput wires the search field to the results query.
export function onSearchInput(run: (text: string) => void) {
  return debounce((text: string) => run(text.trim()), 250);
}
