"""Cold upgrade checks for a nonempty, single-manager PostgreSQL installation."""
import hashlib
import http.client
import pwd
import socket
import time
import json
import os
import re
import subprocess
import tempfile
import uuid
from pathlib import Path
from contextlib import contextmanager
from bundle import digest, require, run
from node import inventory
from supervisor import save


def compatibility(query):
    # Compare the old business columns across additive migrations, including 013 -> 020.
    values = inventory(query)
    for table in ("database", "schema_migrations", "fleet_nodes", "fleet_placements", "jobs"):
        values.pop(table, None)
    for table, expr in {
        "jobs": "to_jsonb(t)-'fleet_worker'",
        "cli_sessions": "to_jsonb(t)-'last_used_at'",
        "login_invitations": "to_jsonb(t)",
        "login_mail_usage": "to_jsonb(t)",
        # Normalize missing 020 columns to the migration defaults. Actual
        # ciphertext, identifiers and flags must survive backup and restore.
        "releases": """('{"runtime_configured":false,"runtime_names":[],
          "runtime_cipher":null,"runtime_secret_id":null,"runtime_egress":false}'::jsonb
          || to_jsonb(t))-'workload'-'plugin_revision'""",
    }.items():
        values[table] = query(f"""SELECT count(*),encode(sha256(convert_to(coalesce(
          string_agg(v,'' ORDER BY v COLLATE "C"),''),'UTF8')),'hex')
          FROM (SELECT ({expr})::text AS v FROM deploypop.{table} t) q""")
    # A new table must start empty. Once linked, the external identity must
    # survive every backup and restore. Expiring verification tickets are transient.
    if query("SELECT to_regclass('deploypop.login_identities')"):
        values["login_identities"] = query("""SELECT encode(sha256(convert_to(coalesce(
            string_agg(v,'' ORDER BY v COLLATE "C"),''),'UTF8')),'hex')
            FROM (SELECT to_jsonb(t)::text AS v FROM deploypop.login_identities t) q""")
    else:
        values["login_identities"] = hashlib.sha256(b"").hexdigest()
    if query("SELECT to_regclass('deploypop.fleet_nodes')"):
        require(query("""SELECT count(*) FROM deploypop.releases WHERE runtime IS NOT NULL
             AND workload IS DISTINCT FROM CASE WHEN runtime IN ('static','vite') THEN 'static' ELSE 'web' END""") == "0",
                "workload changed")
        require(query("SELECT count(*) FROM deploypop.fleet_control") == "0", "fleet requires separate operator")
    if query("SELECT to_regclass('deploypop.protected_volumes')"):
        require(query("SELECT count(*) FROM deploypop.protected_volumes") == "0", "separate volume controller required")
    return hashlib.sha256(json.dumps(values, sort_keys=True).encode()).hexdigest()


def shadow_ready(folder, plan, directory, url, identity):
    # No route socket, agent, public listener or external delivery in this disposable copy.
    exe = directory/"api"
    exe.write_bytes((folder/"api").read_bytes())
    require(digest(exe) == plan["roles"]["api"]["sha256"], "shadow API changed")
    exe.chmod(0o755)
    inbox = directory/"inbox"
    inbox.mkdir(mode=0o700)
    if identity:
        os.chown(inbox, pwd.getpwnam(identity["user"]).pw_uid, -1)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1",0))
        port = sock.getsockname()[1]
    env = dict(DEPLOYPOP_DATABASE_URL=url, DEPLOYPOP_LISTEN_ADDR=f"127.0.0.1:{port}",
               DEPLOYPOP_DEV_MAIL_DIR=str(inbox))
    proc = subprocess.Popen([exe], env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                            stderr=subprocess.DEVNULL, **identity)
    try:
        for _ in range(100):
            require(proc.poll() is None, "shadow API stopped")
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            try:
                c.request("GET", "/readyz")
                response = c.getresponse()
                if response.status == 200 and json.load(response) == {"status":"ready"}:
                    require(proc.poll() is None, "shadow API lost")
                    return
            except ConnectionRefusedError:
                pass
            finally:
                c.close()
            time.sleep(.1)
        raise RuntimeError("shadow API not ready")
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=12)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()


class ReleaseData:
    def database_container(self, db):
        if db is None:
            return self.cfg["postgres"]
        require(db == self.shadow_name and self.shadow_id != self.cfg["postgres"], "unverified database")
        return self.shadow_id

    @contextmanager
    def shadow(self, name):
        # Only an ephemeral cluster receives the dump. No CREATEDB on the source.
        image = run("docker", "inspect", "-f", "{{.Image}}", self.cfg["postgres"])
        require(re.fullmatch("sha256:[0-9a-f]{64}", image), "invalid postgres image")
        with tempfile.TemporaryDirectory(dir=self.base) as temp:
            root = Path(temp)
            os.chown(root, -1, pwd.getpwnam("dplive").pw_gid)
            root.chmod(0o710)
            sock = root/"pg"
            sock.mkdir()
            admin = "verify_" + uuid.uuid4().hex
            self.shadow_id = run("docker","run","--pull=never","-d","--network=none","--name",name,
                "--mount",f"type=bind,src={sock},dst=/var/run/postgresql",
                "-e","POSTGRES_HOST_AUTH_METHOD=trust","-e","POSTGRES_USER="+admin,
                "-e","POSTGRES_DB="+name, image, "-c","listen_addresses=")
            self.shadow_name = name
            def setup(sql):
                return run("docker", "exec", "-i", self.shadow_id, "psql", "-XAt", "-w", "-v",
                           "ON_ERROR_STOP=1", "-U", admin, "-d", name, input=sql.encode())
            try:
                for _ in range(90):
                    try:
                        if (run("docker","exec",self.shadow_id,"cat","/proc/1/comm") == "postgres"
                                and setup("SELECT 1") == "1"):
                            break
                    except RuntimeError:
                        pass
                    time.sleep(.5)
                else:
                    raise RuntimeError("disposable postgres unavailable")
                require(setup("SELECT system_identifier FROM pg_control_system()")
                        != self.cfg["database_system"], "restore would touch source")
                # The application role has the same limited ownership as on the source.
                setup(f'CREATE ROLE "{self.user}" LOGIN NOSUPERUSER NOCREATEDB; '
                      f'ALTER DATABASE "{name}" OWNER TO "{self.user}"; '
                      f'GRANT EXECUTE ON FUNCTION pg_control_system() TO "{self.user}";')
                self.shadow_url = f"postgres://{self.user}@/{name}?sslmode=disable&host={sock}"
                yield
            finally:
                run("docker","rm","-fv",self.shadow_id)
                self.shadow_id = self.shadow_name = self.shadow_url = None

    def sql(self, sql, db=None):
        return run("docker", "exec", "-i", self.database_container(db), "psql", "-XAt", "-w", "-v",
                   "ON_ERROR_STOP=1", "-U", self.user, "-d", db or self.db, input=sql.encode())

    def history(self, db=None):
        return [line.split("|") for line in self.sql(
            'SELECT name,checksum FROM deploypop.schema_migrations ORDER BY name COLLATE "C"', db).splitlines()]

    def idle(self):
        require(self.sql("""SELECT (SELECT count(*) FROM deploypop.jobs WHERE state IN ('queued','leased'))+
            (SELECT count(*) FROM deploypop.releases WHERE status IN
            ('uploading','queued','building','built','deploying','verifying'))""") == "0", "in-flight work")

    def backup(self, path):
        with path.open("xb") as out:
            subprocess.run(["docker", "exec", self.cfg["postgres"], "pg_dump", "-w", "-U", self.user,
                            "-Fc", "-d", self.db], stdout=out, stderr=subprocess.PIPE, check=True, timeout=600)
            os.fsync(out.fileno())

    def restore(self, path, name):
        require(re.fullmatch("dp_verify_[a-f0-9]{32}", name) and name != self.db, "unsafe restore")
        with path.open("rb") as stream:
            run("docker", "exec", "-i", self.database_container(name), "pg_restore", "--no-owner", "--no-privileges", "-w", "--exit-on-error",
                "-U", self.user, "-d", name, stdin=stream, timeout=600)

    def snapshot(self, generation, target, rollback):
        name = "dp_verify_" + uuid.uuid4().hex
        path = self.home / "backups" / f"{generation}-{name}.dump"
        before = compatibility(self.sql)
        self.backup(path)
        with self.shadow(name):
            self.restore(path, name)
            shadow = lambda sql: self.sql(sql, name)
            require(self.history(name) == self.history() and compatibility(shadow) == before,
                    "restored data mismatch")
            for folder, plan in filter(None, (target, rollback)):
                self.migrate(folder, plan, name)
                require(self.history(name) == plan["history"] and compatibility(shadow) == before,
                        "upgrade or rescue incompatible")
            require(compatibility(self.sql) == before, "baseline changed during freeze")
            save(path.with_suffix(".json"), dict(sha256=digest(path), baseline=before,
                 release=digest(target[0]/"manifest.json"), restored=True))
            self.frozen = before

    def migrate(self, folder, plan, db=None):
        # Common is provisioned by the host. Neither credentials nor a DSN enter argv.
        if db:
            self.database_container(db)
        target = self.shadow_url if db else self.url
        if not db:
            require(self.frozen == compatibility(self.sql), "new writes after backup")
        with tempfile.TemporaryDirectory(dir=self.base) as scratch:
            exe = Path(scratch)/"migrate"
            exe.write_bytes((folder/"migrate").read_bytes())
            require(digest(exe) == plan["roles"]["migrate"]["sha256"], "migration artifact drift")
            exe.chmod(0o755)
            Path(scratch).chmod(0o755)
            identity = dict(user="dplive", group="dplive", extra_groups=[])
            run(exe, **identity, env={"DEPLOYPOP_DATABASE_URL": target}, timeout=300)
            if db:
                shadow_ready(folder, plan, Path(scratch), target, identity)
        if not db:
            require(compatibility(self.sql) == self.frozen, "business data changed")
