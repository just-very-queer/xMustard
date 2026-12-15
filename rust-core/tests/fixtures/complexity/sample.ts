// cx cyclo=1 cog=0 nest=0
export function plain(a: number): number {
  return a + 1;
}

// cx cyclo=4 cog=6 nest=3
export function nested(xs: number[]): number {
  let n = 0;
  for (const x of xs) {
    if (x > 0) {
      for (let i = 0; i < x; i++) {
        n += i;
      }
    }
  }
  return n;
}

// cx cyclo=4 cog=4 nest=1
export function grade(n: number): string {
  if (n > 90) {
    return "a";
  } else if (n > 80) {
    return "b";
  } else if (n > 70) {
    return "c";
  } else {
    return "d";
  }
}

// cx cyclo=5 cog=4 nest=1
export function logic(a: boolean, b: boolean, c: boolean, d: boolean): boolean {
  if ((a && b) || (c && d)) {
    return true;
  }
  return false;
}

// cx cyclo=3 cog=1 nest=1
export function kind(n: number): string {
  switch (n) {
    case 1:
      return "one";
    case 2:
      return "two";
    default:
      return "many";
  }
}

// cx cyclo=2 cog=2 nest=1
export function fact(n: number): number {
  if (n <= 1) {
    return 1;
  }
  return n * fact(n - 1);
}

// cx cyclo=3 cog=3 nest=2
export function safe(f: () => number): number {
  try {
    return f();
  } catch (e) {
    return e instanceof Error ? 1 : 0;
  }
}

// cx cyclo=4 cog=7 nest=3
export function find(grid: number[][]): boolean {
  outer: for (const row of grid) {
    for (const v of row) {
      if (v < 0) {
        break outer;
      }
    }
  }
  return false;
}

// cx cyclo=2 cog=1 nest=1
export function outer(xs: number[]): number {
  // cx cyclo=3 cog=3 nest=2
  const inner = (x: number): number => {
    if (x > 0) {
      while (x > 10) {
        x--;
      }
    }
    return x;
  };
  if (xs.length === 0) {
    return 0;
  }
  return inner(xs[0]);
}

// cx cyclo=3 cog=5 nest=3
export function each(xs: number[], f: (x: number) => void): void {
  xs.forEach((x) => {
    for (let i = 0; i < x; i++) {
      if (i % 2 === 0) {
        f(i);
      }
    }
  });
}

// cx cyclo=1 cog=0 nest=0
export function opt(a?: { b?: number }): number {
  return a?.b ?? 0;
}

export class Tree {
  // cx cyclo=2 cog=2 nest=1
  depth(n: number): number {
    if (n === 0) {
      return 0;
    }
    return this.depth(n - 1);
  }

  // a call of the free function of the same name is not recursion
  // cx cyclo=1 cog=0 nest=0
  size(): number {
    return size(this.depth(0));
  }
}

// cx cyclo=1 cog=0 nest=0
export function size(n: number): number {
  return n;
}

export class Counter {
  // a static method recurses through its class name
  // cx cyclo=2 cog=2 nest=1
  static fact(n: number): number {
    if (n <= 1) {
      return 1;
    }
    return n * Counter.fact(n - 1);
  }
}

// a sequence inside a closure does not break the enclosing one
// cx cyclo=4 cog=2 nest=0
export function anyNested(a: boolean, xs: boolean[], b: boolean): boolean {
  return a || xs.some((x) => x && b) || b;
}

// a ternary in a loop's increment is header, not nested inside the loop
// cx cyclo=3 cog=2 nest=1
export function stride(n: number, f: boolean): number {
  let t = 0;
  for (let i = 0; i < n; i = f ? i + 1 : i + 2) {
    t++;
  }
  return t;
}

export interface Shape {
  area(): number;
}
