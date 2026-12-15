// cx cyclo=1 cog=0 nest=0
export function plain(a) {
  return a + 1;
}

// cx cyclo=4 cog=6 nest=3
export function nested(xs) {
  let n = 0;
  for (const x of xs) {
    if (x > 0) {
      let i = 0;
      do {
        n += i;
        i++;
      } while (i < x);
    }
  }
  return n;
}

// cx cyclo=4 cog=4 nest=1
export function grade(n) {
  if (n > 90) return "a";
  else if (n > 80) return "b";
  else if (n > 70) return "c";
  else return "d";
}

// cx cyclo=5 cog=4 nest=1
export function logic(a, b, c, d) {
  if (a && b || c && d) {
    return true;
  }
  return false;
}

// cx cyclo=3 cog=5 nest=3
export function each(xs, f) {
  xs.forEach(function (x) {
    for (const k in x) {
      if (k) {
        f(k);
      }
    }
  });
}
