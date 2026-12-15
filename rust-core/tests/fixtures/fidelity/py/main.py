from app.report import render
from app.ledger import new_ledger


def main():
    ledger = new_ledger()
    return render(ledger)
