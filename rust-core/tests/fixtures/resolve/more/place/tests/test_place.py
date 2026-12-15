from tests.conftest_util import fixture_value


def test_value():
    assert fixture_value() == 1
