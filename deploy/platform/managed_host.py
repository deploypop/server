"""Existing systemd/Docker installation. This module never bootstraps an empty host."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
from urllib.parse import urlsplit, parse_qs
from builder_link import Builder, PROFILE
import zipfile

from bundle import ROLES, MANIFEST, compatible_sources, digest, require, run
from local_host import until
from node import inventory, bindings
from release_data import ReleaseData, compatibility
from supervisor import EMPTY, save
import ingress

HOME = Path("/var/lib/deploypop-release")
ETC = Path("/etc/deploypop/live")
BASE = Path("/opt/deploypop-live")
WEB = "dp-managed-web"


def trusted(path, private=False):
    s = path.lstat()
    require(path.resolve() == path and s.st_uid == 0 and not s.st_mode & (0o077 if private else 0o022),
            "unsafe operator path")
    return path


def validate(cfg):
    require(cfg["mode"] in ("managed-systemd-v1","managed-three-v1") and re.fullmatch("[a-z0-9]{25}", cfg["cluster"])
            and re.fullmatch("[0-9]+", cfg["database_system"])
            and re.fullmatch(r"dp-(?:agent|build-agent)", cfg["agent_unit"])
            and all(re.fullmatch("[a-f0-9]{64}", cfg[k]) for k in
                    ("postgres", "gateway", "legacy_web", "canary_sha256", "mail_key_sha256"))
            and re.fullmatch("[0-9a-f-]{36}", cfg["canary_app"])
            and cfg["api"] == "api.deploypop.com" and cfg["suffix"] == "apps.deploypop.com"
            and re.fullmatch("checks-[a-z0-9-]+", cfg["checks"])
            and cfg["policy_port"] in (18081, 19443), "invalid managed profile")
    if "worker_context_user" in cfg:
        require(cfg["mode"] == "managed-three-v1" and cfg["worker_context_user"] == "dplive",
                "unsupported context owner")
    if cfg["mode"] == "managed-three-v1":
        require(cfg["agent_unit"] == "dp-agent" and re.fullmatch("[a-z0-9]{25}", cfg["worker"])
                and re.fullmatch("[A-Za-z0-9_][A-Za-z0-9_-]*", cfg["worker_context"]),
                "three-node profile required")
    for key in ("api", "website", "canary", "suffix"):
        host = ingress.hostname(cfg[key])
        require(host.split(".")[-1] not in ("invalid","test","example","localhost","local")
                and not re.search(r"(^|\.)example\.(com|net|org)$", host), "reserved host")
    require(cfg["canary"].endswith("." + cfg["suffix"]), "wrong canary domain")


def require_domain_recovery(source):
    """Reject the legacy SQL-only 013 recovery inputs before adoption."""
    with zipfile.ZipFile(source/"api.zip") as archive:
        if "internal/postgres/migrations/013_custom_domains.sql" in archive.namelist():
            require({"internal/publish/domains.go", "internal/gateway/domain.go"}
                    <= set(archive.namelist()), "missing custom-domain recovery code")


def database_endpoint(url, postgres):
    require(url.scheme in ("postgres","postgresql") and not url.fragment
            and all(v and re.fullmatch("[a-z_][a-z0-9_]*", v) for v in (url.username, url.path[1:])),
            "unsupported DB URL")
    if url.hostname == "127.0.0.1":
        ports = json.loads(docker("inspect","-f","{{json .NetworkSettings.Ports}}", postgres))
        require(url.query in ("", "sslmode=disable","sslmode=require") and
                ports["5432/tcp"] == [{"HostIp":"127.0.0.1","HostPort":str(url.port or 5432)}], "wrong port")
        return
    query = parse_qs(url.query, strict_parsing=True, keep_blank_values=True)
    require(url.netloc.endswith("@") and set(query) == {"host","sslmode"} and query["sslmode"] == ["disable"]
            and len(query["host"]) == 1 and re.fullmatch(r"/[a-zA-Z0-9_./-]+",query["host"][0]),
            "invalid socket URL")
    directory = Path(query["host"][0])
    mounts = json.loads(docker("inspect","-f","{{json .Mounts}}", postgres))
    require(directory.resolve() == directory and (directory/".s.PGSQL.5432").is_socket()
            and docker("inspect","-f","{{.HostConfig.NetworkMode}}", postgres) == "none"
            and any(m["Type"] == "bind" and Path(m["Source"]) == directory and
                    m["Destination"] in ("/var/run/postgresql","/run/postgresql") for m in mounts),
            "socket not bound to pinned postgres")


def local(port, path, host=None, status=False):
    args = ["curl", "-q", "-sS", "--noproxy", "*", "--max-time", "6"]
    args += ["-o", "/dev/null", "-w", "%{http_code}"] if status else ["-f"]
    if host:
        args += ["-H", "Host: " + host]
    return subprocess.check_output([*args, f"http://127.0.0.1:{port}"+path], stderr=subprocess.PIPE, timeout=8)


def process(unit):
    pid = int(run("systemctl", "show", unit, "-p", "MainPID", "--value"))
    require(pid > 1, "inactive role")
    return Path("/proc")/str(pid)


def environment(unit):
    return dict(item.split("=", 1) for item in (process(unit)/"environ").read_text().split("\0")
                if item.startswith("DEPLOYPOP_"))


def docker(*args):
    return run("docker", *args)


class ManagedHost(ReleaseData):
    home, base = HOME, BASE
    adoption_required = True
    remote = None

    def __init__(self):
        require(os.geteuid() == 0 and os.uname().sysname == "Linux", "root Linux adapter required")
        for path in (HOME, HOME/"sources", HOME/"bundles", HOME/"reviews", HOME/"backups"):
            require(trusted(path, True).is_dir(), "private release state required")
        for path in (HOME/"platform.pub", BASE, BASE/"bin", ETC):
            trusted(path)
        self.cfg = cfg = json.loads(trusted(ETC/"release.json", True).read_bytes())
        validate(cfg)
        self.units = {"api":"dp-api", "publisher":"dp-publisher", "build-agent":cfg["agent_unit"]}
        self.remote = None
        if cfg["mode"] == "managed-three-v1":
            trusted(PROFILE, True)
            self.remote = Builder()
            self.units.pop("build-agent")
        common = trusted(ETC/"common").read_text().splitlines()
        self.url, = [line.split("=",1)[1] for line in common if line.startswith("DEPLOYPOP_DATABASE_URL=")]
        url = urlsplit(self.url)
        self.db, self.user = url.path[1:], url.username
        database_endpoint(url, cfg["postgres"])
        require(docker("info","-f","{{.Swarm.Cluster.ID}}") == cfg["cluster"]
                and self.sql("SELECT system_identifier FROM pg_control_system()") == cfg["database_system"],
                "wrong database or cluster")
        for role, name in (("postgres","dp-live-postgres"),("gateway","dp-live-gateway")):
            require(docker("inspect","-f","{{.Id}}", name) == cfg[role], "container drift")
        self.checks = BASE/cfg["checks"]/"socket"
        require((self.checks/"audit.sock").is_socket(), "browser socket unavailable")

    def config_inputs(self):
        files = [ETC/"release.json", ETC/"common", ETC/"mail", ETC/"edge", BASE/"Caddyfile",
                 HOME/"platform.pub", PROFILE if self.remote else HOME/"bootstrap"]
        data = [digest(trusted(p)) for p in files]
        if self.remote:
            state = self.remote.status(HOME/"platform.pub")
            data += [state["config"], state["bootstrap"]]
        data += [run("systemctl", "cat", unit) for unit in (*self.units.values(), "dp-edge")]
        return data

    @staticmethod
    def config_digest(data):
        return hashlib.sha256(json.dumps(data).encode()).hexdigest()

    def config(self):
        return self.config_digest(self.config_inputs())

    def approved_profile(self, folder, plan):
        inputs = self.config_inputs()
        actual = self.config_digest(inputs)
        if actual == plan["config"]:
            return True
        # An operator may separately attest a new Caddyfile for one signed release.
        # Reconstruct the original profile to reject any other concurrent changes.
        release = digest(folder/MANIFEST)
        path = self.home/"ingress"/release/actual
        if not (path/"signature").is_file():
            return False
        document = trusted(path/"inventory")
        run("openssl", "pkeyutl", "-verify", "-rawin", "-pubin", "-inkey", self.home/"platform.pub",
            "-in", document, "-sigfile", trusted(path/"signature"))
        record = json.loads(document.read_bytes())
        previous = record.get("previous_caddyfile")
        if not isinstance(previous, str) or not re.fullmatch("[0-9a-f]{64}", previous):
            return False
        # Caddyfile is the fifth digest in the immutable v1 input sequence.
        original = [*inputs[:4], previous, *inputs[5:]]
        return self.config_digest(original) == plan["config"] and record == dict(
            format="deploypop.ingress.v1", release=release, version=folder.name,
            previous_config=plan["config"], config=actual,
            previous_caddyfile=previous, caddyfile=inputs[4])

    def inventory_docker(self, *args):
        if args[:1] != ("--context",):
            return docker(*args)
        require(len(args) == 5 and args[1] == self.cfg["worker_context"] and
                (args[2:] == ("info", "-f", "{{.Swarm.NodeID}}") or
                 (args[2:4] == ("volume", "inspect") and re.fullmatch(
                     r"dp-assets-[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", args[4]))),
                "unexpected runtime query")
        if self.cfg.get("worker_context_user") == "dplive":
            return run("/usr/sbin/runuser", "-u", "dplive", "--", "/usr/bin/docker", *args)
        return docker(*args)

    def inventory(self):
        compatibility(self.sql)
        return dict(database=inventory(self.sql), config=self.config(),
                    bindings=bindings(self.sql, self.cfg["cluster"], self.inventory_docker, self.cfg.get("worker"),
                                      self.cfg.get("worker_context")))

    def capture(self, folder):
        self.idle()
        history = self.history()
        require(len(history) >= 13, "baseline too old")
        if self.remote:
            require_domain_recovery(HOME/"sources"/folder.name)
        folder.mkdir(mode=0o700)
        plan = dict(format=1, generation=1, parent=EMPTY, version=folder.name, config=self.config(),
                    architecture=os.uname().machine, history=history, roles={}, builder=(self.remote.status(HOME/"platform.pub")["bootstrap"]
                    if self.remote else digest(HOME/"bootstrap")),
                    homepage=self.page())
        if self.remote:
            plan["source_scope"] = "reviewed-recovery-inputs-only"
        for role in ROLES:
            archive = HOME/"sources"/folder.name/(role+".zip")
            path = folder/role
            absent = False
            if role == "website":
                save(path, self.legacy())
            elif role == "build-agent" and self.remote:
                self.remote.request("read", target=path)
            elif role == "prewarm" and self.remote and not os.path.lexists(BASE/"bin"/role):
                absent = True
                path.write_bytes(b"absent\n")
            else:
                shutil.copyfile(trusted(BASE/"bin"/role), path)
                path.chmod(0o500)
            if role in ("api","publisher","migrate"):
                with zipfile.ZipFile(archive) as z:
                    require([[n.removeprefix("internal/postgres/"), hashlib.sha256(z.read(n)).hexdigest()]
                             for n in sorted(z.namelist()) if n.startswith("internal/postgres/migrations/")]
                            == history, "historical source mismatch")
            plan["roles"][role] = dict(Source=digest(archive), sha256=digest(path))
            if absent:
                plan["roles"][role]["absent"] = True
        self.check(folder, plan)
        save(folder/MANIFEST, plan)

    def legacy(self):
        cid = self.cfg["legacy_web"]
        mounts = json.loads(docker("inspect", "-f", "{{json .Mounts}}", cid))
        tree, = [Path(m["Source"]) for m in mounts if m["Destination"] == "/web" and not m["RW"]]
        require(tree.parent == BASE and re.fullmatch("web-[a-z0-9-]+", tree.name), "legacy website mount")
        trusted(tree)
        paths = sorted(tree.rglob("*"))
        require(not any(p.is_symlink() for p in paths), "unexpected link")
        files = [(str(p.relative_to(tree)),digest(p)) for p in paths if p.is_file()]
        return dict(container=cid, tree=hashlib.sha256(json.dumps(files).encode()).hexdigest())

    def builder(self, active, plan):
        if getattr(self, "remote", None):
            return (self.remote.status(HOME/"platform.pub")["bootstrap"]
                    if "image_id" not in plan["roles"]["website"] else digest(active/"build-agent"))
        return HOME/"bootstrap" if "image_id" not in plan["roles"]["website"] else active/"build-agent"

    def package_options(self):
        return dict(native=True, config=self.config(), remote=getattr(self,"remote",None))

    def build_env(self):
        if self.remote:
            return None
        settings = environment(self.units["build-agent"])
        return dict(PATH=os.environ["PATH"], HOME="/root", DOCKER_HOST="unix:///var/run/docker.sock", **{
            key: settings[key] for key in ("DEPLOYPOP_AGENT_CONFIG","DEPLOYPOP_BUILD_DIR","DEPLOYPOP_GO_PROXY")
            if key in settings})

    def builder_digest(self, prior):
        builder = self.builder(*prior)
        return builder if getattr(self,"remote",None) else digest(builder)

    def validate_rescue(self, prior, target, rescue):
        if self.remote:
            require_domain_recovery(self.home/"sources"/rescue[0].name)
        require(rescue[1]["builder"] == self.builder_digest(prior), "wrong rescue builder")
        with tempfile.TemporaryDirectory(dir=self.home) as tmp:
            compatible_sources(self.home/"sources"/prior[0].name, prior[1],
                               self.home/"sources"/target[0].name, Path(tmp))
            for role in ROLES:
                require(digest(Path(tmp)/(role+".zip")) == rescue[1]["roles"][role]["Source"],
                        "unexpected rescue code")

    def dispatch(self, prior, target):
        require(target[1]["builder"] == self.builder_digest(prior), "wrong builder")
        self.preflight(*prior)
        self.inventory()

    def preload(self, folder, plan):
        require(self.approved_profile(folder, plan) and plan["version"] == folder.name, "profile drift")
        for role in ROLES:
            require(plan["roles"][role]["Source"] == digest(self.home/"sources"/folder.name/(role+".zip")),
                    "source drift")
        web = plan["roles"]["website"]
        if "image_id" not in web:
            require(self.legacy() == json.loads((folder/"website").read_bytes()), "legacy website drift")
        else:
            image = web["image_id"]
            require(re.fullmatch("sha256:[0-9a-f]{64}", image), "invalid web image")
            docker("load","-i",folder/"website")
            require(docker("image","inspect","-f","{{.Id}}",image) == image, "website not cached")

    def stop(self):
        if self.remote:
            self.remote.request("stop")
        self.stop_website()
        # Retired containers may already have been pruned. Docker errors still fail closed.
        legacy = self.cfg["legacy_web"]
        if docker("ps", "-aq", "--no-trunc", "--filter", "id=" + legacy):
            docker("stop", legacy)
        run("systemctl","stop",*self.units.values())
        docker("stop",self.cfg["gateway"])
        for unit in self.units.values():
            require(run("systemctl","show",unit,"-p","MainPID","--value") == "0", "writer still running")

    def absent_tool(self, plan):
        if plan["roles"]["prewarm"].get("absent"):
            return True
        if not self.remote or "recovery_for" not in plan:
            return False
        # The rescue can contain a rebuilt tool with embedded migrations.
        # Installation is governed by the signed parent's installed role set.
        state = json.loads((self.home/"deployment.json").read_bytes())
        ref = state["baseline"]["release"]
        if plan["parent"] != ref["digest"]:
            return False
        from bundle import check_manifest
        folder = self.home/"bundles"/ref["name"]
        require(digest(folder/MANIFEST) == ref["digest"], "changed parent")
        return check_manifest(folder, self.home/"platform.pub")["roles"]["prewarm"].get("absent", False)

    def removable_tools(self):
        from bundle import check_manifest
        state = json.loads((self.home/"deployment.json").read_bytes())
        refs = [state["active"], (state.get("pending") or {}).get("target")]
        for ref in filter(None, refs):
            folder = self.home/"bundles"/ref["name"]
            require(digest(folder/MANIFEST) == ref["digest"], "changed release")
            yield check_manifest(folder, self.home/"platform.pub")["roles"]["prewarm"]["sha256"]

    def start(self, folder, plan):
        for role in ROLES:
            if role == "website" or (role == "build-agent" and self.remote):
                continue
            if role == "prewarm" and self.absent_tool(plan):
                tool = BASE/"bin"/role
                if os.path.lexists(tool):
                    require(digest(trusted(tool)) in self.removable_tools(), "unknown prewarm")
                    tool.unlink()
                continue
            with tempfile.NamedTemporaryFile(dir=BASE/"bin", delete=False) as f:
                with (folder/role).open("rb") as src:
                    shutil.copyfileobj(src,f)
                f.flush()
                os.fchmod(f.fileno(),0o755)
                os.fsync(f.fileno())
            os.replace(f.name,BASE/"bin"/role)
        run("systemctl","start","dp-api")
        until(lambda: local(18080,"/readyz"))
        docker("start",self.cfg["gateway"])
        run("systemctl","start","dp-publisher")
        if self.remote:
            self.remote.activate(folder)
        else:
            run("systemctl","start",self.units["build-agent"])
        web = plan["roles"]["website"]
        if "image_id" in web:
            self.run_website(web)
        else:
            docker("start",self.cfg["legacy_web"])
        until(lambda: self.check(folder,plan), 30)
        self.started = folder, plan

    def stop_website(self):
        if docker("ps","-aq","--filter","name=^/"+WEB+"$"):
            cid = docker("inspect","-f","{{.Id}}", WEB)
            require(docker("inspect","-f",'{{index .Config.Labels "io.deploypop.managed"}}',cid)
                    == self.cfg["cluster"], "unmanaged website")
            docker("stop",cid)
            docker("rm",cid)

    def run_website(self, web, preview=False):
        options = ("--rm",) if preview else ("--name",WEB,"--restart","unless-stopped")
        binding = "127.0.0.1::8080" if preview else "127.0.0.1:4177:8080"
        return docker("run","-d",*options,"--pull=never","--read-only",
                   "--user","30071:30071","--security-opt","no-new-privileges","--cap-drop","ALL",
                   "--label","io.deploypop.managed="+self.cfg["cluster"],"--pids-limit","96",
                   "--cpus","1","--memory","640m","--log-opt","max-size=1m","--log-opt","max-file=2",
                   "--mount",f"type=bind,src={self.checks},dst=/checks,readonly",
                   "-e","DEPLOYPOP_WEB_ORIGIN=https://"+self.cfg["website"],"-p",binding,
                   "--entrypoint","node",web["image_id"],"/app/start.mjs")

    def verify_website(self, port, plan):
        site = self.cfg["website"]
        require(hashlib.sha256(local(port,"/",site)).hexdigest() == plan["homepage"], "wrong homepage")
        if "website_only" in plan:
            guide = local(port, "/deploy", site)
            require(hashlib.sha256(guide).hexdigest() == plan["website_only"]["guide"], "wrong guide")

    def preview_website(self, folder, plan):
        cid = self.run_website(plan["roles"]["website"], preview=True)
        try:
            address = docker("port",cid,"8080/tcp")
            require(re.fullmatch(r"127[.]0[.]0[.]1:[0-9]+",address), "unexpected preview binding")
            until(lambda: self.verify_website(int(address.split(":")[1]),plan), 20)
        finally:
            docker("stop",cid)

    def replace_website(self, folder, plan):
        self.stop_website()
        self.run_website(plan["roles"]["website"])
        until(lambda: self.verify_website(4177,plan), 20)

    def page(self):
        return hashlib.sha256(local(4177,"/",self.cfg["website"])).hexdigest()

    def check(self, folder, plan):
        require(self.approved_profile(folder, plan) and plan["version"] == folder.name
                and self.history() == plan["history"], "schema or profile drift")
        run("systemctl","is-active","--quiet","dp-edge")
        if self.remote:
            state = self.remote.status(HOME/"platform.pub")
            require(state["running"] == state["installed"] == plan["roles"]["build-agent"]["sha256"],
                    "wrong remote agent")
        for role in ("invite", "migrate", "prewarm"):
            if role == "prewarm" and self.absent_tool(plan):
                require(not os.path.lexists(BASE/"bin"/role), "unexpected tool")
                continue
            require(digest(trusted(BASE/"bin"/role)) == plan["roles"][role]["sha256"], "tool drift")
        for role, unit in self.units.items():
            require(digest(process(unit)/"exe") == plan["roles"][role]["sha256"], "wrong process")
        api = environment("dp-api")
        require(api.get("DEPLOYPOP_SOURCE_DIR") and api.get("DEPLOYPOP_AGENT_ADDR") and api.get("DEPLOYPOP_ROUTE_SOCKET")
                and api["DEPLOYPOP_DATABASE_URL"] == self.url and api["DEPLOYPOP_SITE_SUFFIX"] == self.cfg["suffix"]
                and environment("dp-publisher")["DEPLOYPOP_DATABASE_URL"] == self.url, "wrong live database")
        pid = int(docker("inspect","-f","{{.State.Pid}}",self.cfg["gateway"]))
        require(pid > 1 and digest(Path(f"/proc/{pid}/root/gateway")) == plan["roles"]["gateway"]["sha256"],
                "gateway drift")
        web = plan["roles"]["website"]
        if "image_id" in web:
            require(docker("inspect","-f","{{.State.Running}} {{.Image}}",WEB) == "true "+web["image_id"],
                    "wrong website image")
        else:
            require(docker("inspect","-f","{{.State.Running}}",self.cfg["legacy_web"]) == "true" and
                    self.legacy() == json.loads((folder/"website").read_bytes()), "wrong legacy site")
        require(json.loads(local(18080,"/readyz")) == {"status":"ready"} and
                local(18080,"/v1/apps",status=True) == b"401" and self.page() == plan["homepage"], "local drift")

    def preflight(self, folder, plan):
        if "website_only" in plan:
            # The two official hosts share the managed web process, with isolated browser origins.
            hosts = [self.cfg["website"]]
            if hosts[0] == "hello.apps.deploypop.com":
                hosts.append("deploypop.com")
            for site in hosts:
                addresses = ingress.resolve(site)
                require(addresses and addresses == set(self.cfg["addresses"]), "wrong website DNS")
                for address in addresses:
                    for path, expected in (("/",plan["homepage"]),("/deploy",plan["website_only"]["guide"])):
                        status, response, body = ingress.get(site,address,path,ingress.connect)
                        mime = "text/html" if path == "/" else "text/markdown"
                        require(status == 200 and body == expected and
                                response.getheader("Content-Type","").split(";")[0] == mime,
                                "wrong public website or guide")
        release, image = self.sql("""SELECT r.id, r.image_digest FROM deploypop.apps a
            JOIN deploypop.services s ON a.id=s.app_id JOIN deploypop.releases r ON r.id=s.verified_release_id
            WHERE a.status='active' AND s.desired_state='running' AND a.id='""" + self.cfg["canary_app"] + "'").split("|")
        ingress.check(self.cfg, plan["homepage"], release, image, environment("dp-api"),
                      int(self.sql("SELECT reserved FROM deploypop.login_mail_usage")),
                      lambda host: int(local(self.cfg["policy_port"],"/internal/tls?domain="+host,status=True)))

    def canary(self):
        self.preflight(*self.started)
        self.inventory()

    def mail_check(self, since):
        require(self.sql(f"""SELECT EXISTS(SELECT FROM deploypop.login_challenges
            WHERE encode(sha256(convert_to(email_key,'UTF8')),'hex')='{self.cfg["mail_key_sha256"]}'
            AND email_key NOT LIKE '%.invalid' AND delivery='sent' AND consumed_at IS NOT NULL
            AND sent_at > to_timestamp({float(since)}) AND sent_at > now()-interval '15 minutes')""")=="t",
            "no recent receipt and login")
