// throttle runs fn at most once per interval, however often it is called.
export function throttle<T extends unknown[]>(fn: (...args: T) => void, interval: number) {
  let last = 0;
  return (...args: T) => {
    const now = Date.now();
    if (now - last >= interval) {
      last = now;
      fn(...args);
    }
  };
}
