def format_amount(n):
    return "%d.%s" % (n // 100, pad(n % 100))


def pad(n):
    return "0%d" % n if n < 10 else "%d" % n
