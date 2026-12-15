def ghost():
    return 5


def vanished():
    return 6


class Relic:
    # a method, so never a global-tier definer of `phantom`: impact on it reads the
    # unplaced wildcard import of `backend/app/wild.py`
    def phantom(self):
        return 7
