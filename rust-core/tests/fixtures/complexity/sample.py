# cx cyclo=1 cog=0 nest=0
def plain(a):
    return a + 1


# cx cyclo=4 cog=6 nest=3
def nested(xs):
    n = 0
    for x in xs:
        if x > 0:
            while x > 10:
                x -= 1
                n += x
    return n


# cx cyclo=4 cog=4 nest=1
def grade(n):
    if n > 90:
        return "a"
    elif n > 80:
        return "b"
    elif n > 70:
        return "c"
    else:
        return "d"


# cx cyclo=5 cog=4 nest=1
def logic(a, b, c, d):
    if a and b or c and d:
        return True
    return False


# cx cyclo=3 cog=1 nest=1
def kind(n):
    match n:
        case 1:
            return "one"
        case 2:
            return "two"
        case _:
            return "many"


# cx cyclo=2 cog=2 nest=1
def fact(n):
    if n <= 1:
        return 1
    return n * fact(n - 1)


# cx cyclo=3 cog=3 nest=2
def safe(f):
    try:
        return f()
    except ValueError as e:
        return 1 if e.args else 0


# cx cyclo=2 cog=1 nest=1
def outer(xs):
    # cx cyclo=3 cog=3 nest=2
    def inner(x):
        if x > 0:
            while x > 10:
                x -= 1
        return x

    if not xs:
        return 0
    return inner(xs[0])


# cx cyclo=2 cog=2 nest=2
def pick(xs):
    return list(map(lambda x: 1 if x else 0, xs))


# cx cyclo=3 cog=3 nest=2
def scan(xs):
    for x in xs:
        if x:
            break
    else:
        return None
    return xs


class Tree:
    # cx cyclo=2 cog=2 nest=1
    def depth(self, n):
        if n == 0:
            return 0
        return self.depth(n - 1)

    # cx cyclo=2 cog=2 nest=1
    @classmethod
    def count(cls, n):
        if n == 0:
            return 0
        return cls.count(n - 1)


class Bag:
    # a call of the builtin of the same name is not recursion
    # cx cyclo=1 cog=0 nest=0
    def len(self):
        return len(self.items)


class Counter:
    # a static method has no receiver: its first parameter is an argument
    # cx cyclo=1 cog=0 nest=0
    @staticmethod
    def tally(n):
        return n.tally(0)

    # @staticmethod is read from the tree: a comment or a decorator whose arguments
    # span lines between it and the def does not hide it
    # cx cyclo=1 cog=0 nest=0
    @staticmethod
    # retried
    @retry(
        times=3,
    )
    def again(n):
        return n.again()

    # a static method recurses through its class name
    # cx cyclo=2 cog=2 nest=1
    @staticmethod
    def fact(n):
        if n <= 1:
            return 1
        return n * Counter.fact(n - 1)

    # `self` is an ordinary name in Python: a static method's first parameter named so
    # is no receiver
    # cx cyclo=1 cog=0 nest=0
    @staticmethod
    def again_self(self):
        return self.again_self()


# nor is a free function's parameter named `self`
# cx cyclo=1 cog=0 nest=0
def detached(self):
    return self.detached()
