import { matchRoute, Route } from "./router";

// navigateTo moves the app to a new address.
export function navigateTo(routes: Route[], urlPath: string): string {
  const hit = matchRoute(routes, urlPath);
  history.pushState({}, "", urlPath);
  return hit ? hit.name : "not-found";
}
