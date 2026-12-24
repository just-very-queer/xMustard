"""Plain-text receipts."""


def render(cart):
    lines = [f"{quantity} x {name}: {price * quantity:.2f}" for name, price, quantity in cart.lines]
    lines.append(f"total: {cart.total():.2f}")
    return "\n".join(lines)
