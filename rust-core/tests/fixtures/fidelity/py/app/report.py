from app import Ledger
from app.util import format_amount


def header():
    return "balance: "


def render(ledger: Ledger):
    return header() + format_amount(ledger.balance())
