from app.ledger import Ledger, new_ledger


class Store:
    def __init__(self):
        self.books = {}

    def save(self, name, ledger: Ledger):
        self.books[name] = ledger

    def lookup(self, name):
        return self.books.get(name) or new_ledger()
