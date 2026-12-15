from app.util.math import clamp


def parse_amount(s):
    try:
        return clamp(int(s))
    except ValueError:
        return 0
