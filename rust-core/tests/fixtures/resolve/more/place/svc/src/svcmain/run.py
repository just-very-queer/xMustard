import types

from nsplug import hook


def start():
    types.MappingProxyType()
    return hook.fire()
