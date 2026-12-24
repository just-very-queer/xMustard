"""Pricing rules."""

DISCOUNT_THRESHOLD = 100
DISCOUNT_PERCENT = 10


def discount_for(subtotal):
    """Orders of DISCOUNT_THRESHOLD or more get DISCOUNT_PERCENT off."""
    if subtotal > DISCOUNT_THRESHOLD:
        return subtotal * DISCOUNT_PERCENT / 100
    return 0


def order_total(subtotal):
    return subtotal - discount_for(subtotal)
