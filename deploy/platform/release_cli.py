#!/usr/bin/python3 -I
"""Dedicated sudo entry point. No remote paths, environment overrides or signing key."""
import base64
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import sys
import subprocess
import tempfile
import zipfile

if __name__ == "__main__":
    os.chdir("/")
    os.umask(0o077)
    os.environ.clear()
    os.environ.update(PATH="/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", HOME="/root",
                      DOCKER_HOST="unix:///var/run/docker.sock")
    sys.path.insert(0, "/usr/local/lib/deploypop-release")

from bundle import ROLES, MANIFEST, digest, require, run
from supervisor import Supervisor, save
import website_release


def validate_source(path, role):
    with zipfile.ZipFile(path) as archive:
        items = archive.infolist()
        require(0 < len(items) <= 10000 and sum(i.file_size for i in items) <= 150 << 20,
                "source exceeds limits")
        seen = set()
        for item in items:
            name = item.filename
            allowed = (r"(?:public/[a-zA-Z0-9_.-]+|(?:health/)?[a-z-]+\.mjs|package(?:-lock)?\.json)"
                       if role == "website" else
                       r"(?:go\.(?:mod|sum)|deploypop-go\.txt|(?:cmd|internal)/(?:[a-zA-Z0-9_-]+/)+[a-zA-Z0-9_.-]+\.(?:go|sql|json|cjs|sh))")
            require(re.fullmatch(allowed, name) and not Path(name).name.startswith(".")
                    and not name.endswith("_test.go") and name.casefold() not in seen
                    and (item.external_attr >> 16) & 0o170000 in (0, 0o100000)
                    and item.compress_type in (0, 8), "unexpected source entry")
            seen.add(name.casefold())
        if role == "website":
            require({"public/index.html", "package.json"} <= seen, "incomplete website")
        else:
            require("go.mod" in seen and f"cmd/{role}/main.go" in seen and
                    archive.read("deploypop-go.txt").strip() == ("cmd/" + role).encode(), "wrong role")
        require(archive.testzip() is None, "corrupt source")


def receive(home, name, stream):
    dest = home / "sources" / name
    require(not dest.exists() and not (home / "bundles" / name).exists(), "version exists")
    sha = hashlib.sha256()
    with tempfile.TemporaryDirectory(dir=dest.parent) as temp:
        for role in ROLES:
            header = stream.read(4)
            size = int.from_bytes(header, "big")
            require(len(header) == 4 and 0 < size <= 25 << 20, "invalid frame")
            data = stream.read(size)
            require(len(data) == size, "short input")
            sha.update(header)
            sha.update(data)
            path = Path(temp) / (role + ".zip")
            path.write_bytes(data)
            validate_source(path, role)
        require(not stream.read(1), "unexpected trailing data")
        os.rename(temp, dest)
    return sha.hexdigest()


def verify(home, document, signature):
    run("openssl", "pkeyutl", "-verify", "-rawin", "-pubin", "-inkey", home / "platform.pub",
        "-in", document, "-sigfile", signature)


def execute(args, stream, host):
    plain = {"preflight", "check", "mail-check", "recover", "recover-web"}
    named = {"stage", "capture", "prepare", "review", "submit", "inspect", "attest",
             "adopt", "deploy", "rollback", "prepare-web", "verify-web", "deploy-web", "rollback-web"}
    require((len(args) == 1 and args[0] in plain) or
            (len(args) == 2 and args[0] in named and
             re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,47}(?:-rescue)?", args[1])), "invalid action")
    op, name = args[0], args[1] if len(args) == 2 else None
    if op in ("stage", "capture", "prepare", "deploy", "prepare-web", "deploy-web", "verify-web"):
        require(len(name) <= 48 and not name.endswith("-rescue"), "reserved release name")
    home = host.home
    c = Supervisor(home, host)
    if name:
        folder = home / "bundles" / name
        manifest = folder / MANIFEST
        inventory = home / "reviews" / name / "inventory"

    def receipt(status, doc=None, **extra):
        return dict(status=status, version=name, generation=json.loads(manifest.read_bytes())["generation"],
                    digest=digest(doc or manifest), **extra)

    if op == "prepare-web":
        website_release.prepare(c, name, stream, validate_source)
        return receipt("prepared")
    if op in ("verify-web", "deploy-web", "rollback-web"):
        website_release.switch(c, name, op)
        return receipt({"verify-web":"previewed", "deploy-web":"deployed", "rollback-web":"restored"}[op])
    if op == "stage":
        with c.lock():
            require(not c.state["pending"] and not c.state.get("maintenance"), "recovery required")
            return dict(status="staged", version=name, generation=c.state["generation"]+1,
                        digest=receive(home, name, stream))
    if op == "capture":
        with c.lock():
            require(not c.state["active"] and not c.state["pending"] and not c.state["generation"],
                    "already managed")
            host.capture(folder)
            return receipt("captured")
    if op == "prepare":
        c.prepare(name)
        rescue = folder.with_name(name+"-rescue") / MANIFEST
        return receipt("prepared", **({"rescue": digest(rescue)} if rescue.exists() else {}))
    if op in ("review", "inspect", "submit", "attest"):
        with c.lock():
            doc = inventory if op in ("inspect", "attest") else manifest
            if op == "inspect":
                require(not c.state["active"] and not c.state["pending"], "already managed")
                ref, target = c.resolve(name)
                host.idle()
                host.check(*target)
                host.preflight(*target)
                doc.parent.mkdir(mode=0o700, exist_ok=True)
                require(not (doc.parent / "signature").exists(), "already attested")
                save(doc, dict(release=ref, inventory=host.inventory()))
            if op in ("review", "inspect"):
                return receipt("review" if op == "review" else "inventory", doc,
                               document=base64.b64encode(doc.read_bytes()).decode())
            signature = stream.read(65)
            require(len(signature) == 64, "expected detached signature")
            with tempfile.NamedTemporaryFile(dir=doc.parent) as tmp:
                tmp.write(signature)
                tmp.flush()
                verify(home, doc, tmp.name)
                dest = doc.parent / "signature"
                if dest.exists():
                    require(dest.read_bytes() == signature, "conflicting approval")
                else:
                    os.link(tmp.name, dest)
            return receipt("signed" if op == "submit" else "attested", doc)
    if op == "adopt":
        verify(home, inventory, inventory.parent / "signature")
        record = json.loads(inventory.read_bytes())
        require(record["release"] == c.resolve(name)[0], "wrong inventory")
        host.preflight(*c.resolve(name)[1])
        c.adopt(name, record["inventory"])
    if op == "deploy":
        with c.lock():
            s = c.state
            require(s["active"] and not s["pending"] and not s.get("maintenance"), "adoption required")
            plan = c.resolve(name)[1][1]
            require("website_only" not in plan, "use deploy-web for a website candidate")
            back = name+"-rescue" if plan["history"] != host.history() else None
        c.apply(name, back)
    with c.lock():
        s = c.state
        if op == "rollback":
            require(not s["pending"] and not s.get("maintenance") and s["previous"]
                    and s["previous"]["name"] == name, "wrong rollback target")
            require("website_only" not in c.load(s["active"])[1], "use rollback-web")
            c.recover(previous=True)
        if op == "recover-web":
            website_release.recover(c)
        if op == "recover":
            if not s["pending"] and not s.get("maintenance"):
                active = c.load(s["active"])
                try:
                    host.check(*active)
                except (OSError, RuntimeError, subprocess.SubprocessError):
                    pass
                else:
                    raise RuntimeError("healthy, no recovery required")
            if (s["pending"] or {}).get("website_only"):
                website_release.recover(c)
            else:
                c.recover()
        if op == "recover" and not s["active"] and s.get("phase") == "unmanaged":
            raise RuntimeError("unmanaged baseline restored, inspect again")
        ref = s["active"]
        require(ref and not s["pending"] and not s.get("maintenance") and
                (not name or name == ref["name"]), "unverified release")
        folder, plan = c.load(ref)
        name, manifest = ref["name"], folder / MANIFEST
        host.check(folder, plan)
        host.preflight(folder, plan)
        if op == "preflight":
            host.idle()
        if op == "preflight" or getattr(host,"remote",None):
            host.inventory()
        if op == "mail-check":
            host.mail_check(s["time"])
            return receipt("mail-verified", manifest)
        return receipt({"recover-web":"recovered", "recover":"recovered", "preflight":"preflight"}.get(op, "verified"), manifest,
                       ingress="verified", mail="transport-only")


if __name__ == "__main__":
    from managed_host import ManagedHost
    try:
        with contextlib.redirect_stdout(sys.stderr):
            result = execute(sys.argv[1:], sys.stdin.buffer, ManagedHost())
        print(json.dumps(result))
    except Exception as error:
        print("Release not verified:", type(error).__name__, file=sys.stderr)
        sys.exit(1)
