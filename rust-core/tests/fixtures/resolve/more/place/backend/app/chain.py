import app.models


def chain():
    return app.models.Outer.Inner.run()
