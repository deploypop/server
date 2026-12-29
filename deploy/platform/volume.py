"""Private operator tool for a verified SQLite release on a LINSTOR volume.

Never creates a filesystem, force-promotes a device or chooses a winning replica.
Run only from a trusted root-owned directory outside application mounts.
"""

import ipaddress
import json
import os
from pathlib import Path
import re
import socket
import stat
import subprocess
import sys
import time

UUID = r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}"
NODE = r"[a-z][a-z0-9-]{0,47}"


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def private(address):
    addr = ipaddress.IPv4Address(address)
    return any(
        addr in ipaddress.ip_network(net)
        for net in ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
    )


def resource(plan):
    require(re.fullmatch(UUID, plan["volume"]), "invalid storage id")
    return "dp" + plan["volume"].replace("-", "")


def members(plan):
    nodes = plan["nodes"]
    require(isinstance(nodes, dict) and nodes, "no members")
    runners, addresses = {}, set()
    for name, node in nodes.items():
        require(
            re.fullmatch(NODE, name)
            and private(node["ip"])
            and node["ip"] not in addresses,
            "invalid or duplicate node",
        )
        addresses.add(node["ip"])
        require(
            set(node) <= {"pool", "ip", "storage_only"}
            and re.fullmatch(NODE, node.get("pool", ""))
            and type(node.get("storage_only", False)) is bool,
            "fully replicated storage required",
        )
        if not node.get("storage_only"):
            runners[name] = node
    require(runners, "no runtime member")
    return runners


def provision(plan):
    """Create empty resources only, never reset or reuse an existing definition."""
    res = resource(plan)
    members(plan)
    data = plan["nodes"]
    size = plan["mib"]
    require(type(size) is int and size > 0, "invalid size")
    # Disable automatic property rewrites on topology changes. Never reduce the
    # required number of data replicas merely because a node disappeared.
    yield ["resource-definition", "create", res]
    options = {
        "DrbdOptions/auto-quorum": "disabled",
        "DrbdOptions/auto-add-quorum-tiebreaker": "false",
        "DrbdOptions/Net/protocol": "C",
        "DrbdOptions/Net/ping-int": "2",
        "DrbdOptions/Net/timeout": "40",
        "DrbdOptions/Net/ko-count": "2",
        "DrbdOptions/Net/connect-int": "2",
        "DrbdOptions/Resource/auto-promote": "no",
        "DrbdOptions/Resource/quorum": "majority",
        "DrbdOptions/Resource/on-no-quorum": "io-error",
        "DrbdOptions/Resource/on-no-data-accessible": "io-error",
        "DrbdOptions/Resource/quorum-minimum-redundancy": str(len(data) // 2 + 1),
    }
    for key, value in options.items():
        yield ["resource-definition", "set-property", res, key, value]
    yield ["volume-definition", "create", res, str(size) + "M"]
    for name, node in data.items():
        yield ["resource", "create", name, res, "--storage-pool", node["pool"]]


def release(plan):
    data = members(plan)
    resource(plan)
    route = plan["route"]
    require(
        all(
            re.fullmatch(UUID, field)
            for field in [
                plan["fs"],
                plan["service"],
                route["App"],
                route["Operation"],
                route["Release"],
            ]
        )
        and private(route["IP"])
        and re.fullmatch(r"sha256:[a-f0-9]{64}", route["Digest"])
        and re.fullmatch(
            r"[A-Za-z0-9][A-Za-z0-9_-]{0,62}[.](db|sqlite|sqlite3)", plan["sqlite"]
        )
        and plan["attachment"] in ("", "media", "uploads", "attachments")
        and re.fullmatch(r"[a-z0-9][a-z0-9.-]*(?::[0-9]+)?", plan["registry"])
        and type(plan["port"]) is int
        and 1024 <= plan["port"] <= 65535,
        "invalid release",
    )
    return data


def endpoint(plan, ca, certificate, key):
    peers = release(plan)
    return {
        **plan["route"],
        "Addresses": [f"{node['ip']}:{plan['port']}" for node in peers.values()],
        "CA": ca,
        "Certificate": certificate,
        "Key": key,
    }


def boot_units():
    # Reactor and the satellite must not race drbd@ while attaching a volume.
    return {
        "/etc/systemd/system/"
        + name
        + ".service.d/volumes.conf": "[Unit]\nWants=drbd-configured.target\nAfter=drbd-configured.target\n"
        for name in ("drbd-reactor", "linstor-satellite")
    }


def units(plan):
    release(plan)
    res = resource(plan)
    base = "/etc/deploypop/" + res
    mount = "srv-" + res + ".mount"
    files = boot_units()
    return {
        **files,
        "/etc/systemd/system/" + res + "-retry.timer": f"""[Unit]
Description=Check unattended DRBD resource {res}
PartOf=drbd-reactor.service
After=drbd-reactor.service
[Timer]
OnActiveSec=5s
OnUnitInactiveSec=3s
AccuracySec=250ms
[Install]
WantedBy=drbd-reactor.service
""",
        "/etc/systemd/system/" + res + "-retry.service": f"""[Unit]
Description=Recheck DRBD promotion eligibility for {res}
Requisite=drbd-reactor.service
After=drbd-reactor.service
ConditionPathExists=/run/systemd/system/drbd-services@{res}.target.d/reactor.conf
ConditionPathExists=/etc/drbd-reactor.d/{res}.toml
[Service]
Type=oneshot
WorkingDirectory={base}
ExecStart=/usr/bin/python3 -I {base}/volume.py retry plan.json
""",
        "/etc/systemd/system/" + mount: f"""[Unit]
Description=Exclusive SQLite filesystem {res}
[Mount]
What=/dev/drbd/by-res/{res}/0
Where=/srv/{res}
Type=ext4
Options=nosuid,nodev,noexec
TimeoutSec=10
""",
        "/etc/systemd/system/" + res + ".service": f"""[Unit]
Description=Verified SQLite application {res}
Requires=docker.service {mount}
After=docker.service {mount}
BindsTo={mount}
[Service]
Type=exec
Restart=on-failure
RestartSec=2
WorkingDirectory={base}
ExecStart=/usr/bin/python3 -I {base}/volume.py serve plan.json
ExecStopPost=-/usr/bin/docker rm -f {res}
TimeoutStopSec=10
""",
        "/etc/drbd-reactor.d/" + res + ".toml": f"""[[promoter]]
[promoter.resources.{res}]
start = ["{mount}", "{res}.service"]
stop-services-on-exit = true
""",
    }


def run(*cmd):
    return subprocess.check_output(cmd, text=True, timeout=15).strip()


def writable(state, res):
    require(
        len(state) == 1
        and state[0]["name"] == res
        and state[0]["role"] == "Primary"
        and not state[0]["suspended"]
        and len(state[0]["devices"]) == 1,
        "not sole primary",
    )
    dev = state[0]["devices"][0]
    require(
        dev["volume"] == 0
        and dev["quorum"] is True
        and dev["disk-state"] == "UpToDate",
        "quorum or local data missing",
    )


def verify_policy(plan, local, state, text):
    nodes = plan["nodes"]
    require(local in members(plan), "storage-only host")
    writable(state, resource(plan))
    peers = state[0]["connections"]
    require(
        len(peers) == len(nodes) - 1
        and {c["name"] for c in peers} == set(nodes) - {local}
        and all(c.get("peer-role") != "Primary" for c in peers),
        "unexpected DRBD membership",
    )
    expected = {
        "quorum": "majority",
        "quorum-minimum-redundancy": str(len(nodes) // 2 + 1),
        "on-no-quorum": "io-error",
        "on-no-data-accessible": "io-error",
        "auto-promote": "no",
        "disk-flushes": "yes",
        "md-flushes": "yes",
        "allow-two-primaries": "no",
        "protocol": "C",
    }
    for name, value in expected.items():
        count = len(peers) if name in ("protocol", "allow-two-primaries") else 1
        found = re.findall(r"(?m)^\s*" + re.escape(name) + r"\s+([^;\s]+);", text)
        require(found == [value] * count, "unsafe DRBD property: " + name)


# Executed as the app uid in an operator-pinned, networkless helper.
# Preserve the database plus WAL, journals and attachments while quiescent.
COPY = """
import os,stat,sqlite3,shutil,sys
from pathlib import Path
for name in sys.argv[2:]:
    source=Path('/source',name)
    dest=Path('/target',name)
    if any(dest.iterdir()):raise ValueError('destination must be empty')
    for folder,dirs,files in os.walk(source,followlinks=False,onerror=lambda e:sys.exit(2)):
        for entry in dirs+files:
            path=Path(folder,entry)
            st=path.lstat()
            if not (stat.S_ISDIR(st.st_mode) or (stat.S_ISREG(st.st_mode) and st.st_nlink==1)):
                raise ValueError('unsafe entry')
    shutil.copytree(source,dest,dirs_exist_ok=True,copy_function=shutil.copyfile)
db=sqlite3.connect('file:/target/data/'+sys.argv[1]+'?mode=rw',uri=True)
db.execute('PRAGMA trusted_schema=OFF')
if db.execute('PRAGMA integrity_check').fetchall()!=[('ok',)]:raise ValueError('failed integrity check')
db.close()
os.sync()
"""


def seed(plan):
    """One-way offline import, never invoked by the failover path."""
    local = socket.gethostname()
    require(local in release(plan), "not a runtime host")
    res = resource(plan)
    root = Path("/srv", res)
    device = "/dev/drbd/by-res/" + res + "/0"
    require(
        root.is_mount()
        and root.stat().st_dev == os.stat(device).st_rdev
        and run("blkid", "-s", "UUID", "-o", "value", device) == plan["fs"]
        and not any(p for p in root.iterdir() if p.name != "lost+found"),
        "expected a blank mounted target",
    )
    state = json.loads(run("drbdsetup", "status", res, "--json"))
    verify_policy(plan, local, state, run("drbdsetup", "show", res, "--show-defaults"))
    require(
        all(
            c["connection-state"] == "Connected"
            and c["peer_devices"][0]["peer-disk-state"] == "UpToDate"
            for c in state[0]["connections"]
        ),
        "replication incomplete",
    )
    require(
        re.fullmatch(r"[A-Za-z0-9.:/_-]+@sha256:[a-f0-9]{64}", plan["helper"]),
        "pin trusted helper",
    )
    op = plan["route"]["Operation"]
    cmd = ["docker"]
    if plan.get("manager_context"):
        require(re.fullmatch(NODE, plan["manager_context"]), "invalid Docker context")
        cmd += ["--context", plan["manager_context"]]
    service = json.loads(run(*cmd, "service", "inspect", "dp-web-" + op))[0]["Spec"]
    require(
        service["Mode"]["Replicated"]["Replicas"] == 0
        and service["Labels"]["io.deploypop.service"] == plan["service"]
        and service["Labels"]["io.deploypop.operation"] == op
        and service["TaskTemplate"]["ContainerSpec"]["Image"]
        == plan["registry"]
        + "/apps/"
        + plan["route"]["App"]
        + "@"
        + plan["route"]["Digest"],
        "legacy service must be frozen at zero replicas",
    )
    volumes = {"data": ("dp-data-", plan["volume"])}
    if plan["attachment"]:
        volumes[plan["attachment"]] = ("dp-files-", plan["attachment_id"])
    args = []
    for name, (prefix, binding) in volumes.items():
        require(re.fullmatch(UUID, binding), "invalid binding")
        source = prefix + binding
        info = json.loads(run("docker", "volume", "inspect", source))[0]
        require(
            info["Driver"] == "local"
            and info["Scope"] == "local"
            and not info.get("Options")
            and info["Labels"]["io.deploypop.service"] == plan["service"]
            and info["Labels"]["io.deploypop.binding"] == binding
            and not run("docker", "ps", "-q", "--filter", "volume=" + source),
            "wrong or busy local volume",
        )
        args.extend(
            [
                "--mount",
                f"type=volume,src={source},dst=/source/{name},readonly,volume-nocopy",
                "--mount",
                f"type=bind,src={root/name},dst=/target/{name}",
            ]
        )
    for name in volumes:
        (root / name).mkdir(mode=0o700)
        os.chown(root / name, 1000, 1000)
    subprocess.run(
        [
            "docker",
            "run",
            "--rm",
            "--network=none",
            "--pull=never",
            "--read-only",
            "--user=1000:1000",
            "--cap-drop=ALL",
            "--security-opt=no-new-privileges",
            "--pids-limit=32",
            "--memory=384m",
            *args,
            "--entrypoint",
            "/usr/bin/python3",
            plan["helper"],
            "-I",
            "-c",
            COPY,
            plan["sqlite"],
            *volumes,
        ],
        check=True,
    )
    (root / ".seeded").write_text(plan["volume"])
    run("sync", "-f", str(root))


def install(plan, source):
    # Use individual files. Never replace system directories or their modes.
    local = socket.gethostname()
    runners = release(plan)
    require(local in plan["nodes"], "not a member")
    res = resource(plan)
    config = boot_units()
    if local in runners:
        base = Path("/etc/deploypop", res)
        require(
            not base.exists(), "existing release: stop and reconcile before replacing"
        )
        base.mkdir(mode=0o700, parents=True)
        for filename in ("server.crt", "server.key", "ca.crt"):
            run("install", "-m", "0600", str(source / filename), str(base / filename))
        run("install", "-m", "0600", __file__, str(base / "volume.py"))
        (base / "plan.json").write_text(json.dumps(plan))
        config = units(plan)
    for path, content in config.items():
        target = Path(path)
        target.parent.mkdir(parents=True, exist_ok=True)
        if target.exists():
            require(target.read_text() == content, "existing unit conflict")
        else:
            with target.open("x") as stream:
                stream.write(content)
    run("systemctl", "daemon-reload")
    run("systemctl", "enable", "drbd@" + res + ".target")
    if local in runners:
        run("systemctl", "enable", "drbd-reactor")
        run("systemctl", "reload-or-restart", "drbd-reactor")
        run("systemctl", "enable", "--now", res + "-retry.timer")


def can_retry(plan, local, state):
    """Retry only an idle, synchronized candidate with a connected majority."""
    if local not in release(plan) or len(state) != 1:
        return False
    s = state[0]
    if (
        s["name"] != resource(plan)
        or s["role"] != "Secondary"
        or s["suspended"]
        or len(s["devices"]) != 1
    ):
        return False
    d = s["devices"][0]
    if (
        d["volume"] != 0
        or d["open"]
        or d["quorum"] is not True
        or d["disk-state"] != "UpToDate"
    ):
        return False
    members_expected = set(plan["nodes"]) - {local}
    peers = s["connections"]
    if (
        len(peers) != len(members_expected)
        or {c["name"] for c in peers} != members_expected
        or any(c.get("peer-role") == "Primary" for c in peers)
    ):
        return False
    synced = sum(
        c["connection-state"] == "Connected"
        and c["peer-role"] == "Secondary"
        and len(c["peer_devices"]) == 1
        and c["peer_devices"][0]["peer-disk-state"] == "UpToDate"
        for c in peers
    )
    return synced + 1 > len(plan["nodes"]) // 2


def retry(plan):
    # A transient quorum-loss event can stop a just-promoted target. Ask the
    # same Reactor target to retry. DRBD still decides at the time of promotion.
    res = resource(plan)
    state = json.loads(run("drbdsetup", "status", res, "--json"))
    if not can_retry(plan, socket.gethostname(), state):
        return
    target = "drbd-services@" + res + ".target"
    if run("systemctl", "show", "-p", "ActiveState", "--value", target) not in (
        "inactive", "failed"
    ):
        return
    event = run("drbdsetup", "events2", "--now", "--statistics", res).splitlines()[0]
    if "may_promote:yes" in event.split() and "name:" + res in event.split():
        run("systemctl", "--no-block", "--job-mode=fail", "start", target)


def serve(plan):
    ip = release(plan)[socket.gethostname()]["ip"]
    res = resource(plan)
    root = Path("/srv", res)
    route = plan["route"]
    device = "/dev/drbd/by-res/" + res + "/0"

    def check():
        verify_policy(
            plan,
            socket.gethostname(),
            json.loads(run("drbdsetup", "status", res, "--json")),
            run("drbdsetup", "show", res, "--show-defaults"),
        )
        require(
            root.is_mount()
            and root.stat().st_dev == os.stat(device).st_rdev
            and run("blkid", "-s", "UUID", "-o", "value", device) == plan["fs"],
            "wrong mounted volume",
        )

    check()
    if plan.get("require_seed"):
        require(
            (root / ".seeded").read_text() == plan["volume"], "missing seed receipt"
        )
    data = root / "data"
    require(stat.S_ISDIR(data.lstat().st_mode), "invalid data")
    file = data / plan["sqlite"]
    require(
        stat.S_ISREG(file.lstat().st_mode) and file.stat().st_size > 0, "missing SQLite"
    )
    with file.open("rb") as db:
        require(db.read(16) == b"SQLite format 3\0", "invalid SQLite header")
    for suffix in ("-wal", "-shm", "-journal"):
        p = Path(str(file) + suffix)
        if os.path.lexists(p):
            require(stat.S_ISREG(p.lstat().st_mode), "invalid journal")
    image = plan["registry"] + "/apps/" + route["App"] + "@" + route["Digest"]
    require(
        run(
            "docker",
            "network",
            "inspect",
            "-f",
            "{{.Internal}} {{.Driver}} {{.Name}}",
            res,
        )
        == "true bridge " + res,
        "isolated per-volume network required",
    )
    cmd = [
        "docker",
        "run",
        "-d",
        "--pull=never",
        "--rm",
        "--name",
        res,
        "--network",
        res,
        "--read-only",
        "--cap-drop=ALL",
        "--user=1000:1000",
        "--security-opt=no-new-privileges",
        "--cpus=1",
        "--memory=384m",
        "--pids-limit=128",
        "--log-opt=max-size=1m",
        "--log-opt=max-file=2",
        "--env=DATA_DIR=/app/data",
        "--mount",
        f"type=bind,src={data},dst=/app/data",
    ]
    if plan["attachment"]:
        p = root / plan["attachment"]
        require(stat.S_ISDIR(p.lstat().st_mode), "invalid attachments")
        cmd.extend(["--mount", f"type=bind,src={p},dst=/app/{p.name}"])
    cid = run(*cmd, image)
    addr = run(
        "docker",
        "inspect",
        "-f",
        "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",
        cid,
    )
    require(private(addr), "missing application address")
    for _ in range(100):
        try:
            with socket.create_connection((addr, 8080), timeout=0.2):
                break
        except OSError:
            time.sleep(0.05)
    else:
        raise RuntimeError("application unavailable")
    check()
    listener = (
        "OPENSSL-LISTEN:"
        + str(plan["port"])
        + ",bind="
        + ip
        + ",reuseaddr,fork,max-children=128,verify=1,cert=server.crt,key=server.key,cafile=ca.crt,"
        + "commonname=gateway-"
        + route["Operation"]
        + ".internal,openssl-min-proto-version=TLS1.3"
    )
    with subprocess.Popen(["socat", listener, "TCP4:" + addr + ":8080"]) as proxy:
        try:
            while proxy.poll() is None:
                time.sleep(1)
                writable(json.loads(run("drbdsetup", "status", res, "--json")), res)
                require(
                    run("docker", "inspect", "-f", "{{.State.Running}}", cid) == "true",
                    "app exited",
                )
            raise RuntimeError("listener exited")
        finally:
            proxy.terminate()


if __name__ == "__main__":
    command, source = sys.argv[1:]
    cfg = json.loads(Path(source).read_text())
    if command == "provision":
        for args in provision(cfg):
            subprocess.run(["linstor", *args], check=True)
    elif command == "seed":
        seed(cfg)
    elif command == "install":
        install(cfg, Path(source).resolve().parent)
    elif command == "endpoint":
        directory = Path(source).resolve().parent
        result = endpoint(
            cfg,
            *[
                (directory / name).read_text()
                for name in ("ca.crt", "client.crt", "client.key")
            ],
        )
        with (directory / "endpoint.json").open("x") as stream:
            os.fchmod(stream.fileno(), 0o600)
            json.dump([result], stream)
    elif command == "retry":
        retry(cfg)
    elif command == "serve":
        serve(cfg)
    else:
        raise ValueError("unknown action")
