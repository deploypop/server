"""Build one immutable operator release. Signing is a separate operation."""
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import shutil
import zipfile

ROLES = ("api", "gateway", "website", "build-agent", "publisher", "migrate", "invite", "prewarm")
CONTAINERS = ("api", "gateway", "website")
MANIFEST = "manifest.json"


def require(condition, reason):
    if not condition:
        raise RuntimeError(reason)


def digest(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def run(*args, timeout=120, **kwargs):
    result = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            timeout=timeout, **kwargs)
    require(result.returncode == 0, f"{Path(args[0]).name} failed ({result.returncode})")
    return result.stdout.decode().strip()


def check_manifest(folder, public_key):
    manifest = folder / MANIFEST
    run("openssl", "pkeyutl", "-verify", "-pubin", "-inkey", public_key,
        "-in", manifest, "-sigfile", folder / "signature", "-rawin")
    plan = json.loads(manifest.read_bytes())
    require(plan["format"] == 1 and set(plan["roles"]) == set(ROLES), "unsupported release")
    for role, item in plan["roles"].items():
        require(item["sha256"] == digest(folder / role), "damaged artifact: " + role)
    return plan


def build_role(builder, archive, role, target, env, native):
    with archive.open("rb") as stream:
        receipt = json.loads(run(builder, "platform", role, stdin=stream, timeout=660, env=env, umask=0o022))
    require(receipt["Source"] == digest(archive), "source changed")
    ref = receipt["Image"]
    require(re.fullmatch(r"127\.0\.0\.1:[0-9]+/apps/platform-"+role+r"@sha256:[0-9a-f]{64}", ref),
            "unexpected registry receipt")
    run("docker", "pull", "-q", ref)
    image = run("docker", "image", "inspect", "-f", "{{.Id}}", ref)
    if role in (("website",) if native else CONTAINERS):
        run("docker", "save", "-o", target, image)
    else:
        container = run("docker", "create", "--pull=never", image)
        try:
            run("docker", "cp", container + ":/app/server", target)
        finally:
            run("docker", "rm", container)
        target.chmod(0o500)
    return dict(receipt, image_id=image, sha256=digest(target))


def package(builder, source, folder, generation, parent, *, env=None, recovery=None, native=False, config=None, preserve=None, remote=None):
    require(generation > 0 and re.fullmatch(r"[a-f0-9]{64}", parent), "bad release coordinates")
    folder.mkdir(mode=0o700)
    plan = dict(format=1, generation=generation, parent=parent, roles={},
                builder=builder if remote else digest(builder), architecture=os.uname().machine)
    if config is not None:
        plan.update(version=folder.name, config=config)
    for role in ROLES:
        archive = source / (role + ".zip")
        with zipfile.ZipFile(archive) as z:
            if role == "website":
                html = z.read("public/index.html").replace(
                    b"<head>", b'<head><meta name="deploypop-web" content="enabled">', 1)
                plan["homepage"] = hashlib.sha256(html).hexdigest()
            else:
                require(z.read("deploypop-go.txt").strip() == ("cmd/" + role).encode(), "wrong command")
            if role in ("api", "publisher", "migrate"):
                history = [[name.removeprefix("internal/postgres/"), hashlib.sha256(z.read(name)).hexdigest()]
                           for name in sorted(z.namelist()) if name.startswith("internal/postgres/migrations/")]
                require(history and plan.setdefault("history", history) == history, "different migration sets")
        if preserve:
            old, baseline = preserve
            if baseline["roles"][role]["Source"] == digest(archive):
                shutil.copy2(old / role, folder / role)
                plan["roles"][role] = baseline["roles"][role]
                if role == "website":
                    plan["homepage"] = baseline["homepage"]
                continue
        if recovery:
            target, target_plan = recovery
            original = target_plan["roles"][role]
            if original["Source"] == digest(archive):
                shutil.copy2(target / role, folder / role)
                plan["roles"][role] = original
                continue
        if remote:
            receipt = remote.build(builder, archive, role, folder / role)
        else:
            receipt = build_role(builder, archive, role, folder / role, env, native)
        plan["roles"][role] = receipt
        print(role, "download", receipt["Downloads"], "cache", receipt["Hits"], flush=True)
    if recovery:
        plan["recovery_for"] = digest(recovery[0] / MANIFEST)
    (folder / MANIFEST).write_text(json.dumps(plan, sort_keys=True, indent=2) + "\n")
    print("manifest", digest(folder / MANIFEST))
    return plan


if __name__ == "__main__":
    builder, source, folder, generation, parent = sys.argv[1:]
    package(Path(builder).resolve(), Path(source), Path(folder), int(generation), parent)


def compatible_sources(previous, old_plan, candidate, output):
    """Keep all previous application logic, replacing only the approved SQL set."""
    prefix = "internal/postgres/migrations/"
    with zipfile.ZipFile(candidate/"migrate.zip") as z:
        migrations = {n: z.read(n) for n in z.namelist() if n.startswith(prefix)}
    for role in ROLES:
        old = previous/(role+".zip")
        require(digest(old) == old_plan["roles"][role]["Source"], "wrong rollback source")
        with zipfile.ZipFile(old) as src:
            if not any(n.startswith(prefix) for n in src.namelist()):
                shutil.copyfile(old, output/old.name)
                continue
        with zipfile.ZipFile(old) as src, zipfile.ZipFile(output/old.name, "x") as dst:
            embedded = False
            for name in src.namelist():
                if name.startswith(prefix):
                    embedded = True
                    require(migrations.get(name) == src.read(name), "non-additive migration set")
                else:
                    dst.writestr(src.getinfo(name), src.read(name))
            if embedded:
                for name, data in sorted(migrations.items()):
                    dst.writestr(zipfile.ZipInfo(name), data, zipfile.ZIP_DEFLATED)
