import yaml
import demokit


def conf():
    demokit.build()
    return yaml.load("w")
