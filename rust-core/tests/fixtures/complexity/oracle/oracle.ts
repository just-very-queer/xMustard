export function plain(a: number): number {
  return a + 1;
}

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

export function logic(a: boolean, b: boolean, c: boolean, d: boolean): boolean {
  if ((a && b) || (c && d)) {
    return true;
  }
  return false;
}

export function seq(a: boolean, b: boolean, c: boolean, d: boolean): boolean {
  return a && b && c || d;
}

export function kind(n: number): string {
  switch (n) {
    case 1:
      return "one";
    case 2:
    case 3:
      return "few";
    default:
      return "many";
  }
}

export function safe(f: () => number): number {
  try {
    return f();
  } catch (e) {
    return e instanceof Error ? 1 : 0;
  }
}

export function find(grid: number[][]): boolean {
  outer: for (const row of grid) {
    for (const v of row) {
      if (v < 0) {
        break outer;
      }
      if (v === 0) {
        continue outer;
      }
    }
  }
  return false;
}

export function loops(n: number): number {
  let i = 0;
  while (i < n) {
    do {
      i++;
    } while (i % 3 !== 0);
  }
  for (const k in { a: 1 }) {
    i += k.length > 0 ? 1 : 0;
  }
  return i;
}

export class Box {
  size(n: number): number {
    if (n > 0 && n < 10) {
      return n;
    } else if (n >= 10) {
      return 10;
    }
    return 0;
  }
}

export function previs(s: string, i: number, ok: boolean): boolean {
  return i > 0 && s[i - 1] === "x" && ok;
}

export function stride(n: number, f: boolean): number {
  let t = 0;
  for (let i = 0; i < n; i = f ? i + 1 : i + 2) {
    t++;
  }
  return t;
}
