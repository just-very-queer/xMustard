from app.store import Store
from app.report import render
from app.helpers import safe_balance


def serve():
    store = Store()
    ledger = store.lookup("default")
    return render(ledger), safe_balance(ledger)
