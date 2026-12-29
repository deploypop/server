"""Fixed, single-host rehearsal adapter. No production credentials or remote contexts."""
import hashlib
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import time
import uuid
from bundle import CONTAINERS, require, run

HOME = Path("/opt/test")
STATE = HOME / "state"
SOCKET = STATE / "dbsock"
ROUTE = STATE / "private/route/api.sock"
GATEWAY = "dp-local-gateway"
NAMES = dict(gateway=GATEWAY, api="dp-local-api", website="dp-local-web")
LABEL = "io.deploypop.local-supervisor=1"
ENV = {"PATH": "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin", "HOME": "/root"}


def database(name="postgres"):
    return f"postgres://test@/{name}?sslmode=disable&host={SOCKET}"


def pg(tool, *args):
    return run(tool, "-h", SOCKET, "-U", "test", *args, env=ENV)


def query(sql):
    return pg("psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-c", sql)


def until(fn, seconds=12):
    end = time.monotonic() + seconds
    while True:
        try:
            fn()
            return
        except (RuntimeError, subprocess.SubprocessError):
            if time.monotonic() >= end:
                raise
            time.sleep(.3)


def docker(*args, env=ENV):
    return run("docker", *args, env=env)


def request(url, *options):
    return run("curl", "--noproxy", "*", "--max-time", "4", "-sS", *options, url, env=ENV)


def processes():
    for proc in Path("/proc").glob("[0-9]*"):
        try:
            binary = (proc / "exe").readlink()
            if binary.name == "build-agent" and (proc/"cmdline").read_bytes().split(b"\0")[1:2] == [b"platform"]:
                continue
        except (FileNotFoundError, ProcessLookupError):
            continue
        if binary.parent.parent == HOME / "bundles" and binary.name in ("publisher", "build-agent"):
            yield int(proc.name), binary


class LocalHost:
    home = HOME
    containers = CONTAINERS
    workers = ("build-agent", "publisher")
    extra_env = {}
    gateway = GATEWAY
    gateway_port = 443
    manage_workers = True

    def container_name(self, role):
        return self.gateway if role == "gateway" else NAMES[role]

    def __init__(self):
        require(os.getuid() == 0 and (HOME / "disposable").read_text().strip() == "isolated-vm",
                "requires a dedicated rehearsal host")
        layout = HOME/"roles.json"
        cluster = (HOME/"cluster").read_text().strip()
        if layout.exists() and set(json.loads(layout.read_bytes())) <= {"worker","build-agent"}:
            require(re.fullmatch("[a-z0-9]{25}",cluster) and
                    docker("info","-f","{{.Swarm.LocalNodeState}}")=="active" and
                    docker("info","-f","{{.Swarm.NodeID}}")== (HOME/"worker-id").read_text().strip(),
                    "wrong worker")
        else:
            require(docker("info", "-f", "{{.Swarm.Cluster.ID}}") == cluster and
                    (layout.exists() or docker("info", "-f", "{{.Swarm.Nodes}}") == "1"), "wrong swarm")

    def build_env(self):
        return dict(ENV, DEPLOYPOP_AGENT_CONFIG=str(STATE/"private/agent"),
                    DEPLOYPOP_BUILD_DIR=str(HOME/"fixtures"), DEPLOYPOP_GO_PROXY="http://127.0.0.1:5090")

    def history(self):
        if query("select to_regclass('deploypop.schema_migrations')") == "":
            return []
        rows = query('SELECT name,checksum FROM deploypop.schema_migrations ORDER BY name COLLATE "C"')
        return [line.split("|") for line in rows.splitlines()]

    def idle(self):
        if self.history():
            require(query("SELECT count(*) FROM deploypop.jobs WHERE state IN ('queued','leased')") == "0"
                    and query("SELECT count(*) FROM deploypop.releases WHERE status IN "
                              "('uploading','queued','building','built','deploying','verifying')") == "0",
                    "in-flight jobs require reconciliation")

    def preload(self, folder, plan):
        for role in self.containers:
            image = plan["roles"][role]["image_id"]
            require(re.fullmatch("sha256:[a-f0-9]{64}", image), "invalid image")
            try:
                docker("image", "inspect", "-f", "{{.Id}}", image)
            except (RuntimeError, subprocess.SubprocessError):
                docker("load", "-i", folder / role)
            require(docker("image", "inspect", "-f", "{{.Id}}", image) == image, "missing image")

    def snapshot(self, generation, target, rollback):
        backup = HOME / ("backup-" + str(generation) + ".dump")
        pg("pg_dump", "-Fc", "-f", backup, "postgres")
        backup.chmod(0o600)
        name = "dp_check_" + uuid.uuid4().hex
        pg("createdb", name)
        try:
            pg("pg_restore", "-x", "--exit-on-error", "-d", name, backup)
            self.migrate(*target, db=name)
            for folder, plan in filter(None, (target, rollback)):
                if not folder:
                    continue
                self.migrate(folder, plan, db=name)
                cid = docker("run", "--rm", "-d", "--network=host", "--pull=never", "--read-only",
                             "--label", LABEL, "--cap-drop=ALL", "-v", f"{SOCKET}:{SOCKET}",
                             "-e", "DEPLOYPOP_DATABASE_URL=" + database(name),
                             "--tmpfs", "/mail:uid=1000,gid=1000,mode=0700", "-e", "DEPLOYPOP_DEV_MAIL_DIR=/mail",
                             "-e", "DEPLOYPOP_LISTEN_ADDR=127.0.0.1:18281",
                             plan["roles"]["api"]["image_id"])
                try:
                    until(lambda: request("http://127.0.0.1:18281/readyz", "-f"))
                finally:
                    docker("stop", "-t", "4", cid)
        finally:
            pg("dropdb", name)

    def migrate(self, folder, plan, db="postgres"):
        run(folder / "migrate", env=dict(ENV, DEPLOYPOP_DATABASE_URL=database(db)))

    def stop(self):
        # Never target a name, PID or container without checking its owner.
        for name in (self.container_name(r) for r in ("website", "gateway", "api") if r in self.containers):
            found = docker("ps", "-aq", "--no-trunc", "--filter", "name=^/"+name+"$")
            if found:
                require(docker("inspect", "-f", '{{index .Config.Labels "io.deploypop.local-supervisor"}}',
                               found) == "1", "unmanaged container")
                docker("stop", "-t", "6", found)
                docker("rm", found)
        if not self.manage_workers:
            return
        for pid, binary in processes():
            try:
                fd = os.pidfd_open(pid)
                try:
                    if Path(f"/proc/{pid}/exe").readlink() == binary:
                        signal.pidfd_send_signal(fd, signal.SIGTERM)
                finally:
                    os.close(fd)
            except (FileNotFoundError, ProcessLookupError):
                pass
        until(lambda: require(not list(processes()), "previous scheduler is still running"), 20)
        if "api" in self.containers and ROUTE.is_socket():
            ROUTE.unlink()

    def start(self, folder, plan):
        env = dict(ENV, DEPLOYPOP_DATABASE_URL=database(),
                   DEPLOYPOP_AGENT_ADDR="127.0.0.1:19100",
                   DEPLOYPOP_AGENT_CONFIG=str(STATE/"private/agent"),
                   DEPLOYPOP_ROUTE_SOCKET=str(ROUTE), DEPLOYPOP_SITE_SUFFIX="apps.deploypop.com",
                   DEPLOYPOP_SOURCE_DIR=str(STATE/"private/source"),
                   DEPLOYPOP_DEV_MAIL_DIR=str(STATE/"private/mail"),
                   DEPLOYPOP_REGISTRY="127.0.0.1:5000", DEPLOYPOP_GATEWAY=self.gateway,
                   DEPLOYPOP_GATEWAY_ADDR=f"127.0.0.1:{self.gateway_port}", DEPLOYPOP_GATEWAY_CA=str(STATE/"tls/ca"),
                   DEPLOYPOP_RUN_NODE=docker("info", "-f", "{{.Swarm.NodeID}}"),
                   DEPLOYPOP_CLUSTER=(HOME/"cluster").read_text().strip(),
                   DEPLOYPOP_BUILD_DIR=str(HOME/"fixtures"), DEPLOYPOP_GO_PROXY="http://127.0.0.1:5090")
        env.update(self.extra_env)
        def launch(role, *options):
            docker("run", "-d", "--name", self.container_name(role), "--pull=never", "--read-only", "--label", LABEL,
                   "--cap-drop=ALL", "--security-opt=no-new-privileges", *options,
                   plan["roles"][role]["image_id"], env=env)
        if "api" in self.containers:
            mirror = STATE/"private/second"
            options = []
            if (HOME/"fifteen").exists():
                require(mirror.is_mount(), "source mirror not mounted")
                options = ["-e", "DEPLOYPOP_SOURCE_MIRROR="+str(mirror)]
            seed = STATE/"private/route.seed"
            if seed.exists():
                require(seed.stat().st_size==32 and not seed.stat().st_mode&0o077,"invalid signer")
                options += ["-e","DEPLOYPOP_ROUTE_SEED="+str(seed),"-e","DEPLOYPOP_SITE_SUFFIX"]
            launch("api", *options, "--network=host", "-v", f"{SOCKET}:{SOCKET}", "-v", f"{STATE}/private:{STATE}/private",
                   "-e", "DEPLOYPOP_DATABASE_URL", "-e", "DEPLOYPOP_SIGNUP=open",
                   "-e", "DEPLOYPOP_LISTEN_ADDR=127.0.0.1:18081", "-e", "DEPLOYPOP_AGENT_ADDR",
                   "-e", "DEPLOYPOP_PLATFORM_DIGEST", "-e", "DEPLOYPOP_AGENT_CONFIG", "-e", "DEPLOYPOP_DEV_MAIL_DIR",
                   "-e", "DEPLOYPOP_SOURCE_DIR", "-e", "DEPLOYPOP_ROUTE_SOCKET")
            until(lambda: request("http://127.0.0.1:18081/readyz", "-f"))
        if "gateway" in self.containers:
            options = []
            public = STATE/"tls/route.pub"
            if public.exists():
                cache=STATE/("routes-"+self.gateway)
                require(public.stat().st_size==32 and cache.is_dir() and not cache.stat().st_mode&0o077,
                        "private gateway cache required")
                options=["-v",f"{cache}:/route-cache","-e","DEPLOYPOP_ROUTE_PUBLIC_KEY=/tls/route.pub",
                         "-e","DEPLOYPOP_ROUTE_CACHE=/route-cache/table",
                         "-p",f"127.0.0.1:{19443 if self.gateway == GATEWAY else 19444}:8444",
                         "-e","DEPLOYPOP_TLS_POLICY_ADDR=:8444","-e","DEPLOYPOP_PUBLIC_API_HOST"]
                if (STATE/"tls/operator.pub").exists() or (STATE/"tls/initial-policy").exists():
                    options += ["-e","DEPLOYPOP_OPERATOR_KEY=/tls/operator.pub",
                                "-e","DEPLOYPOP_BLOCKLIST=/tls/initial-policy"]
            volumes = STATE/"tls/volumes.json"
            if volumes.exists():
                require(public.exists() and not volumes.is_symlink() and volumes.is_file()
                        and not volumes.stat().st_mode & 0o077, "private signed volume inventory required")
                options += ["-e", "DEPLOYPOP_VOLUME_ROUTES=/tls/volumes.json"]
            launch("gateway", *options, "-p", f"127.0.0.1:{self.gateway_port}:8443", "-v", f"{ROUTE.parent}:{ROUTE.parent}:ro",
                   "-v", f"{STATE}/tls:/tls:ro", "-e", "DEPLOYPOP_TLS_CERT=/tls/ca",
                   "-e", "DEPLOYPOP_TLS_KEY=/tls/key", "-e", "DEPLOYPOP_SITE_SUFFIX", "-e", "DEPLOYPOP_ROUTE_SOCKET")
            for row in query("SELECT id,network_ref FROM deploypop.services WHERE network_ref IS NOT NULL").splitlines():
                service, network = row.split("|")
                require(re.fullmatch("[a-z0-9]{25}", network), "invalid network")
                nw = json.loads(docker("network", "inspect", network))[0]
                require(nw["Internal"] and nw["Attachable"] and nw["Driver"] == "overlay" and
                        nw["Labels"].get("io.deploypop.service") == service, "unowned network")
                try:
                    docker("network", "connect", network, self.gateway)
                except RuntimeError:
                    # A surviving publisher can attach the new gateway concurrently.
                    attached = json.loads(docker("inspect", self.gateway))[0]["NetworkSettings"]["Networks"]
                    if not any(v.get("NetworkID") == network and v.get("EndpointID")
                               for v in attached.values()):
                        raise
        if "website" in self.containers:
            launch("website", "--network=host", "-v", f"{STATE}/checks:/checks:ro",
                   "-v", f"{STATE}/tls/ca:/ca:ro", "-v", f"{STATE}/local.mjs:/local.mjs:ro",
                   "-e", "NODE_EXTRA_CA_CERTS=/ca", "-e", "NODE_OPTIONS=--import=/local.mjs",
                   "-e", "PORT=18080", "-e", "DEPLOYPOP_TEST_API=http://127.0.0.1:18081")
        require(not self.manage_workers or not list(processes()), "duplicate scheduler")
        for role in self.workers:
            with (STATE/(role+".log")).open("ab") as log:
                subprocess.Popen([folder/role], start_new_session=True, cwd=STATE, stdin=subprocess.DEVNULL,
                                 stdout=log, stderr=log, env=env, umask=0o022)
        # After cold boot Swarm can still be assigning replacement tasks.
        # Let the publisher reconcile their IPs before declaring this version bad.
        until(lambda: self.check(folder, plan), seconds=35)

    def canary(self):
        run("python3", HOME/"release.py", "--canary", cwd=HOME, env=ENV, timeout=120)

    def check(self, folder, plan):
        if "api" in self.containers:
            require(self.history() == plan["history"], "schema drift")
        for role in self.containers:
            actual = docker("inspect", "-f", "{{.State.Running}} {{.Image}}", self.container_name(role))
            require(actual == "true "+plan["roles"][role]["image_id"], role+" drift")
        require(not self.manage_workers or sorted(p for _, p in processes()) == sorted(folder/r for r in self.workers),
                "scheduler drift")
        if "api" not in self.containers:
            return
        for route in ("readyz", "healthz"):
            request("http://127.0.0.1:18081/"+route, "-f")
        require(request("http://127.0.0.1:18081/v1/apps", "-o", "/dev/null", "-w", "%{http_code}") == "401",
                "anonymous access")
        if "website" not in self.containers:
            return
        html = subprocess.check_output(["curl","--noproxy","*","--max-time","4","-fsS","http://127.0.0.1:18080/"], env=ENV)
        require(hashlib.sha256(html).hexdigest() == plan["homepage"], "homepage mismatch")
        if "gateway" in self.containers:
            self.routes()

    def routes(self):
        routes = query("SELECT s.app_id,r.id,r.image_digest,s.desired_state FROM deploypop.services s "
                       "JOIN deploypop.releases r ON r.id=s.verified_release_id "
                       "JOIN deploypop.apps a ON a.id=s.app_id WHERE a.status='active' "
                       "AND NOT EXISTS (SELECT 1 FROM deploypop.jobs j WHERE j.service_id=s.id "
                       "AND j.state='leased' AND j.kind IN ('deploy','sleep','wake'))")
        aliases = query("""SELECT a.subdomain,r.id,r.image_digest,s.desired_state FROM deploypop.apps a
                       JOIN deploypop.services s ON s.app_id=a.id JOIN deploypop.releases r ON r.id=s.verified_release_id
                       WHERE a.status='active' AND a.subdomain IS NOT NULL""")
        custom = query("""SELECT c.hostname,r.id,r.image_digest,s.desired_state FROM deploypop.custom_domains c
                      JOIN deploypop.apps a ON a.id=c.app_id JOIN deploypop.services s ON s.app_id=a.id
                      JOIN deploypop.releases r ON r.id=s.verified_release_id
                      WHERE a.status='active' AND c.valid_until>now()""")
        for row in [*routes.splitlines(), *aliases.splitlines(), *custom.splitlines(), "unknown|none|none|stopped"]:
            app, release, image, desired = row.split("|")
            host = app if "." in app else app+".apps.deploypop.com"
            require(re.fullmatch("[a-z0-9.-]+", host), "bad route hostname")
            headers = request("https://"+host+"/", "--connect-to", host+f":443:127.0.0.1:{self.gateway_port}", "--cacert",
                              STATE/"tls/ca", "-D", "-", "-o", "/dev/null").lower()
            if desired == "running":
                require("x-deploypop-release: "+release in headers and "x-deploypop-image: "+image in headers,
                        "gateway target mismatch")
            else:
                require("x-deploypop-release:" not in headers and " 200 " not in headers, "route should be closed")
