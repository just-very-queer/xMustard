import unittest

from shop.cart import Cart
from shop.receipt import render


class ShopTest(unittest.TestCase):
    def cart(self, price, quantity):
        cart = Cart()
        cart.add("tea", price, quantity)
        return cart

    def test_small_order_pays_full_price(self):
        self.assertEqual(self.cart(20, 2).total(), 40)

    def test_order_at_the_threshold_gets_the_discount(self):
        self.assertEqual(self.cart(50, 2).total(), 90)

    def test_large_order_gets_the_discount(self):
        self.assertEqual(self.cart(100, 2).total(), 180)

    def test_receipt_shows_the_total(self):
        self.assertIn("total: 40.00", render(self.cart(20, 2)))
