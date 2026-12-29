"""Fixed manager -> build host transport. Never forward the caller's SSH agent."""
import base64
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
from bundle import MANIFEST, digest, require

PROFILE = Path("/etc/deploypop/live/build.ssh")
LIMIT = 512 << 20


class Builder:
    def request(self, op, data=b"", target=None, **fields):
        header = json.dumps(dict(op=op, size=len(data), **fields)).encode() + b"\n"
        with tempfile.TemporaryFile(dir="/var/lib/deploypop-release") as out:
            subprocess.run(["ssh", "-T", "-F", PROFILE, "-oBatchMode=yes", "-oStrictHostKeyChecking=yes",
                            "-oForwardAgent=no", "-oClearAllForwardings=yes", "-oConnectTimeout=8",
                            "dp-release-build", "sudo", "-n", "/usr/local/sbin/deploypop-builder"],
                           input=header+data, stdout=out, stderr=subprocess.PIPE, check=True,
                           timeout=900 if op == "build" else 150)
            require(out.tell() <= LIMIT, "oversized worker response")
            out.seek(0)
            result = json.loads(out.readline(65536))
            require(result.pop("op") == op, "wrong worker reply")
            if target:
                with target.open("xb") as f:
                    while block := out.read(1 << 20):
                        f.write(block)
                require(digest(target) == result["sha256"], "worker transfer drift")
                target.chmod(0o500)
            require(not out.read(1), "unexpected worker data")
            return result

    def status(self, key):
        result = self.request("status")
        require(result["key"] == digest(key) and result["architecture"] == os.uname().machine,
                "worker key or architecture mismatch")
        return result

    def build(self, builder, archive, role, target):
        result = self.request("build", archive.read_bytes(), target, role=role, builder=builder)
        require(result["Source"] == digest(archive)
                and re.fullmatch(r"127\.0\.0\.1:[0-9]+/apps/platform-"+role+r"@sha256:[0-9a-f]{64}", result["Image"])
                and re.fullmatch("sha256:[0-9a-f]{64}", result["image_id"]), "invalid build receipt")
        return result

    def activate(self, folder):
        self.request("activate", (folder/"build-agent").read_bytes(),
                     manifest=base64.b64encode((folder/MANIFEST).read_bytes()).decode(),
                     signature=base64.b64encode((folder/"signature").read_bytes()).decode())
