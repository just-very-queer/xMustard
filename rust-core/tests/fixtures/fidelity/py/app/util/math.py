def clamp(n):
    return 0 if n < 0 else n


def total_of(*xs):
    return clamp(sum(xs))
