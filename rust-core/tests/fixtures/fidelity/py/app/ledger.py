from app.entry import Entry, total


class Ledger:
    def __init__(self):
        self.entries = []

    def add(self, entry: Entry):
        self.entries.append(entry)

    def balance(self):
        return sum(total(e) for e in self.entries)


def new_ledger():
    return Ledger()
