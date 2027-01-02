"""Assemble a standalone Home Assistant plugin from a source checkout."""
import argparse
import shutil
from pathlib import Path

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("destination", type=Path, help="New directory for ether plugin pack")
dest = parser.parse_args().destination
source = Path(__file__).resolve().parent
dest.mkdir(parents=True)
for name in ("plugin.py", "manifest.json", "settings.schema.json", "README.md"):
    shutil.copyfile(source / name, dest / name)
for name in ("assets", "i18n"):
    shutil.copytree(source / name, dest / name)
shutil.copyfile(source.parent.parent / "python" / "ether_plugin.py", dest / "ether_plugin.py")
