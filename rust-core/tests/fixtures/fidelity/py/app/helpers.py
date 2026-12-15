from .util.math import clamp


def safe_balance(ledger):
    return clamp(ledger.balance())
