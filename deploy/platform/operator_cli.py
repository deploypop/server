#!/usr/bin/python3 -I
"""Root-installed entry point for the isolated platform rehearsal."""
import contextlib
import json
import os
from pathlib import Path
import re
import sys

ROOT = Path("/opt/test")


def execute(args):
    from bundle import MANIFEST, digest, require
    from local_host import LocalHost
    from supervisor import Supervisor

    require(args == ["check"] or (
        len(args) == 2 and args[0] in ("prepare", "deploy")
        and re.fullmatch("[A-Za-z0-9][A-Za-z0-9_-]{0,47}", args[1])
    ), "invalid action")
    host = LocalHost()
    controller = Supervisor(host.home, host)
    if args[0] == "prepare":
        controller.prepare(args[1])
        manifest = host.home / "bundles" / args[1] / MANIFEST
        return dict(status="prepared", version=args[1], digest=digest(manifest),
                    generation=json.loads(manifest.read_bytes())["generation"])
    if args[0] == "deploy":
        controller.apply(args[1])
    with controller.lock():
        state = controller.state
        ref = state["active"]
        require(ref and not state["pending"] and not state.get("maintenance")
                and (args == ["check"] or args[1] == ref["name"]), "release not active")
        folder, plan = controller.load(ref)
        host.check(folder, plan)
        return dict(status="verified", version=ref["name"], digest=ref["digest"],
                    generation=plan["generation"])


if __name__ == "__main__":
    os.chdir(ROOT)
    os.umask(0o022)
    os.environ.clear()
    os.environ.update(PATH="/usr/local/bin:/usr/bin:/bin", HOME="/root")
    sys.path.insert(0, str(ROOT))
    with contextlib.redirect_stdout(sys.stderr):
        receipt = execute(sys.argv[1:])
    print(json.dumps(receipt))
