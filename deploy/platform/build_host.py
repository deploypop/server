#!/usr/bin/python3 -I
"""Dedicated build machine only. The only installable role is a signed build-agent."""
import base64
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sys
import tempfile

if __name__ == "__main__":
    os.chdir("/")
    os.umask(0o077)
    os.environ.clear()
    os.environ.update(PATH="/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", HOME="/root",
                      DOCKER_HOST="unix:///var/run/docker.sock",
                      DOCKER_CONFIG="/var/lib/deploypop-release/docker")
    sys.path.insert(0, "/usr/local/lib/deploypop-release")

from bundle import ROLES, build_role, digest, require, run
from managed_host import HOME, BASE, trusted, docker, process
from release_cli import validate_source, verify

UNIT = "dp-agent"
AGENT = BASE/"bin/build-agent"
WORK = HOME/"work"
IMAGES = (
    "golang@sha256:4d2cf55d41880773be5cf6ad35fbdd53d3555d44e476a7892594482eac973bbe",
    "alpine@sha256:469c9ea410b9215eaee7976ba6c0639039b444be8e5d638f7abbada189971eb2",
    "node@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400",
)


def registry_auth(address, auth):
    port = re.fullmatch(r"127\.0\.0\.1:([1-9][0-9]{0,4})", address)
    require(port and int(port[1]) <= 65535, "loopback registry required")
    decoded = base64.b64decode(auth, validate=True)
    user, _, password = decoded.partition(b":")
    require(user and password and not any(c in decoded for c in b"\r\n\x00"), "invalid registry auth")
    return {"auths": {address: {"auth": auth}}}


def install_registry(home, source=None):
    # Provision only this registry. Never inherit a Docker helper or an agent lease token.
    agent = dict(Registry="127.0.0.1:5000", Token=secrets.token_hex(32))
    config = {"auths": {}}
    if source is not None:
        path = trusted(source, True)
        require(path.is_file() and path.stat().st_mode & 0o777 == 0o600, "private registry file required")
        auths = json.loads(path.read_bytes())["auths"]
        require(isinstance(auths, dict) and len(auths) == 1, "expected one registry")
        address, = auths
        auth = auths[address]["auth"]
        config = registry_auth(address, auth)
        agent.update(Registry=address, Authorization="Basic " + auth)
    home.mkdir(mode=0o700)
    (home/"docker").mkdir(mode=0o700)
    for path, data in ((home/"agent.json", agent), (home/"docker/config.json", config)):
        with path.open("x") as f:
            os.fchmod(f.fileno(), 0o600)
            json.dump(data, f)


def check_registry(home):
    path = trusted(home/"agent.json", True)
    agent = json.loads(path.read_bytes())
    expected = {"auths": {}}
    if "Authorization" in agent:
        scheme, _, auth = agent["Authorization"].partition(" ")
        require(scheme == "Basic", "invalid registry scheme")
        expected = registry_auth(agent["Registry"], auth)
    else:
        require(agent["Registry"] == "127.0.0.1:5000", "unexpected anonymous registry")
    config = trusted(home/"docker", True)/"config.json"
    require(json.loads(trusted(config, True).read_bytes()) == expected, "registry config drift")
    # agent.json already binds both the registry and the exact authorization.
    return digest(path)


def status():
    registry_digest = check_registry(HOME)
    pid = int(run("systemctl", "show", UNIT, "-p", "MainPID", "--value"))
    pool = trusted(WORK/"go-proxy")
    files = [(str(p.relative_to(pool)), digest(trusted(p))) for p in sorted(pool.rglob("*")) if p.is_file()]
    require(files and "runsc" in json.loads(docker("info", "-f", "{{json .Runtimes}}")), "missing dependencies")
    images = [docker("image", "inspect", "-f", "{{.Id}}", image) for image in IMAGES]
    config = [files, images, run("systemctl", "cat", UNIT), registry_digest]
    return dict(architecture=os.uname().machine, key=digest(trusted(HOME/"platform.pub")),
                bootstrap=digest(trusted(HOME/"bootstrap")), installed=digest(trusted(AGENT)),
                running=digest(process(UNIT)/"exe") if pid else None,
                config=hashlib.sha256(json.dumps(config).encode()).hexdigest())


def activate(req, directory, artifact):
    for field in ("manifest", "signature"):
        (directory/field).write_bytes(base64.b64decode(req[field], validate=True))
    verify(HOME, directory/"manifest", directory/"signature")
    plan = json.loads((directory/"manifest").read_bytes())
    require(plan["format"] == 1 and plan["architecture"] == os.uname().machine
            and plan["roles"]["build-agent"]["sha256"] == digest(artifact), "wrong agent")
    require(run("systemctl","show",UNIT,"-p","MainPID","--value") == "0", "agent not stopped")
    with tempfile.TemporaryDirectory(dir=trusted(AGENT.parent)) as scratch:
        exe = Path(scratch)/"build-agent"
        shutil.copyfile(artifact, exe)
        exe.chmod(0o755)
        os.replace(exe, AGENT)
    run("systemctl","start",UNIT)
    require(digest(process(UNIT)/"exe") == digest(artifact), "wrong agent process")


def execute(req, stream, directory):
    op, size = req["op"], req["size"]
    limit = {"activate": 100, "build": 25}.get(op, 0) << 20
    require(0 <= size <= limit, "invalid frame")
    payload = directory/"payload"
    payload.write_bytes(stream.read(size))
    require(payload.stat().st_size == size and not stream.read(1), "bad payload")
    if op == "status":
        return status(), None
    if op == "read":
        return dict(sha256=digest(trusted(AGENT))), AGENT
    if op == "stop":
        run("systemctl","stop",UNIT)
        require(run("systemctl","show",UNIT,"-p","MainPID","--value") == "0", "writer running")
        return {}, None
    if op == "activate":
        activate(req, directory, payload)
        return {}, None
    require(op == "build" and req["role"] in ROLES, "unsupported operation")
    role = req["role"]
    validate_source(payload, role)
    state = status()
    builder = HOME/"bootstrap" if req["builder"] == state["bootstrap"] else AGENT
    require(state["running"] == state["installed"] and digest(builder) == req["builder"], "builder drift")
    env = dict(os.environ, DEPLOYPOP_AGENT_CONFIG=str(HOME/"agent.json"), DEPLOYPOP_BUILD_DIR=str(WORK))
    dest = directory/"artifact"
    return build_role(builder, payload, role, dest, env, True), dest


if __name__ == "__main__":
    try:
        require(len(sys.argv) == 1 and os.geteuid() == 0, "restricted entry")
        with (trusted(HOME, True)/"worker.lock").open("a") as lock, tempfile.TemporaryDirectory(dir=HOME) as tmp:
            stream = sys.stdin.buffer
            request = json.loads(stream.readline(65536))
            # Read-only status must not wait behind a long sandbox build.
            if request["op"] != "status":
                fcntl.flock(lock, fcntl.LOCK_EX)
            result, path = execute(request, stream, Path(tmp))
            print(json.dumps(dict(result, op=request["op"])), flush=True)
            if path:
                with path.open("rb") as src:
                    shutil.copyfileobj(src, sys.stdout.buffer)
    except Exception as error:
        print(type(error).__name__, file=sys.stderr)
        sys.exit(1)
