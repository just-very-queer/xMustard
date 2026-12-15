from myproj import create_app
from myproj import helpers


def test_smoke():
    create_app()
    return helpers.real_help()
