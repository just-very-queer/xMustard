class Entry:
    def __init__(self, amount, fee=0):
        self.amount = amount
        self.fee = fee


def total(entry):
    return entry.amount + entry.fee
