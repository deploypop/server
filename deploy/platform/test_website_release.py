import io
import json
import os
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase
from unittest.mock import patch
import zipfile

from bundle import MANIFEST, ROLES, digest, run
from managed_host import ManagedHost
from release_cli import execute
from supervisor import save
from website_release import public_content


def archive(version):
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w") as z:
        z.writestr("public/index.html", "<head></head>"+version)
        z.writestr("public/deploy.md", "Guide "+version)
        z.writestr("package.json", "{}")
    return out.getvalue()


class Fixture:
    """No API, database, migration, full stop, start or agent activation capability."""
    def __init__(self, home):
        self.home = home
        self.remote = self
        self.built = []
        self.switched = []
        self.live = "one"
        self.failure = None

    def builder(self, folder, plan):
        return plan["roles"]["build-agent"]["sha256"]

    def builder_digest(self, prior):
        return self.builder(*prior)

    def build(self, builder, source, role, dest):
        self.built.append(role)
        dest.write_bytes(source.read_bytes())
        return dict(sha256=digest(dest), Source=digest(source), image_id="sha256:"+digest(dest))

    def config(self):
        return "a"*64

    def history(self):
        return [["migrations/001.sql", "b"*64]]

    def check(self, folder, plan):
        if folder.name != self.live or self.config() != plan["config"]:
            raise RuntimeError("unexpected live state")

    def preload(self, folder, plan):
        for role in ROLES:
            if digest(self.home/"sources"/folder.name/(role+".zip")) != plan["roles"][role]["Source"]:
                raise RuntimeError("wrong source")

    def preflight(self, folder, plan):
        self.check(folder, plan)
        if self.failure == "public" and folder.name == "two":
            raise RuntimeError("public mismatch")

    def preview_website(self, folder, plan):
        if self.failure == "preview":
            raise RuntimeError("preview failure")

    def replace_website(self, folder, plan):
        self.switched.append(folder.name)
        self.live = folder.name
        if self.failure == "interrupt":
            raise KeyboardInterrupt

    def inventory(self):
        return {}


class WebsiteRelease(TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = root = Path(tmp.name)
        self.host = Fixture(root)
        run("openssl", "genpkey", "-algorithm", "ED25519", "-out", root/"key")
        run("openssl", "pkey", "-in", root/"key", "-pubout", "-out", root/"platform.pub")
        self.folder = root/"bundles"/"one"
        self.folder.mkdir(parents=True)
        sources = root/"sources"/"one"
        sources.mkdir(parents=True)
        roles = {}
        for role in ROLES:
            data = archive("one") if role == "website" else role.encode()
            (self.folder/role).write_bytes(data)
            (sources/(role+".zip")).write_bytes(data)
            sha = digest(self.folder/role)
            roles[role] = dict(Source=sha, sha256=sha, image_id="sha256:"+sha)
        plan = dict(version="one", generation=1, format=1, architecture=os.uname().machine,
                    history=self.host.history(), roles=roles, homepage=public_content(sources/"website.zip")[0],
                    config=self.host.config(), parent="0"*64)
        save(self.folder/MANIFEST, plan)
        self.sign("one")
        self.state = root/"deployment.json"
        save(self.state, dict(active=dict(name="one",digest=digest(self.folder/MANIFEST)), generation=1,
                              previous=None, pending=None, maintenance=False))

    def command(self, op, name=None, data=b""):
        return execute([op, name] if name else [op], io.BytesIO(data), self.host)

    def sign(self, name):
        doc = self.root/"bundles"/name/MANIFEST
        run("openssl", "pkeyutl", "-sign", "-rawin", "-inkey", self.root/"key", "-in", doc,
            "-out", self.root/"signature")
        self.command("submit", name, (self.root/"signature").read_bytes())

    def stage(self):
        self.command("prepare-web", "two", archive("two"))

    def test_prepare_preview_switch_rollback(self):
        self.stage()
        self.assertEqual(self.host.built, ["website"])
        self.sign("two")
        self.assertEqual(self.command("verify-web", "two")["status"], "previewed")
        self.assertEqual(self.host.switched, [])
        with self.assertRaises(RuntimeError):
            self.command("deploy", "two")
        self.command("deploy-web", "two")
        with self.assertRaises(RuntimeError):
            self.command("rollback", "one")
        self.command("rollback-web", "one")
        self.assertEqual(self.host.switched, ["two","one"])
        with self.assertRaises(RuntimeError):
            self.command("deploy-web", "two")
        self.assertEqual(self.command("check")["version"], "one")

    def test_tampered_or_unsigned(self):
        self.stage()
        with self.assertRaises(RuntimeError):
            self.command("deploy-web","two")
        self.sign("two")
        (self.root/"bundles/two/website").write_bytes(b"changed")
        with self.assertRaises(RuntimeError):
            self.command("deploy-web","two")
        self.assertFalse(self.host.switched)

    def test_signed_platform_change_rejected(self):
        self.stage()
        doc = self.root/"bundles/two"/MANIFEST
        plan = json.loads(doc.read_bytes())
        plan["roles"]["gateway"]["image_id"] = "sha256:"+"f"*64
        save(doc, plan)
        self.sign("two")
        with self.assertRaisesRegex(RuntimeError,"platform roles"):
            self.command("deploy-web","two")
        self.assertFalse(self.host.switched)

    def test_stale_parent_and_invalid_guide(self):
        self.stage()
        doc = self.root/"bundles/two"/MANIFEST
        plan = json.loads(doc.read_bytes())
        plan["website_only"]["guide"] = "f"*64
        save(doc, plan)
        self.sign("two")
        with self.assertRaisesRegex(RuntimeError, "contents"):
            self.command("verify-web", "two")
        state = json.loads(self.state.read_bytes())
        state["generation"] += 1
        save(self.state, state)
        with self.assertRaisesRegex(RuntimeError, "stale"):
            self.command("deploy-web", "two")
        with self.assertRaisesRegex(RuntimeError, "invalid website recovery"):
            self.command("recover-web")
        self.assertFalse(self.host.switched)

    def test_preview_and_failed_public_check(self):
        self.stage()
        self.sign("two")
        self.host.failure = "preview"
        with self.assertRaisesRegex(RuntimeError,"preview"):
            self.command("deploy-web","two")
        self.assertFalse(self.host.switched)
        self.host.failure = "public"
        with self.assertRaisesRegex(RuntimeError,"public mismatch"):
            self.command("deploy-web","two")
        self.assertEqual(self.host.switched, ["two","one"])
        self.assertEqual(self.command("check")["version"], "one")

    def test_interrupted_recovery_only_touches_website(self):
        self.stage()
        self.sign("two")
        self.host.failure = "interrupt"
        with self.assertRaises(KeyboardInterrupt):
            self.command("deploy-web","two")
        self.host.failure = None
        self.assertEqual(self.command("recover-web")["version"], "one")
        self.assertEqual(self.host.switched, ["two","one"])

    @patch("managed_host.docker")
    def test_preview_cleanup(self, docker):
        host = ManagedHost.__new__(ManagedHost)
        host.cfg = {"cluster":"fixture", "website":"site.example.org"}
        host.checks = self.root
        docker.side_effect = ["temporary-container", "0.0.0.0:3333", ""]
        with self.assertRaisesRegex(RuntimeError, "preview binding"):
            host.preview_website(self.folder, json.loads((self.folder/MANIFEST).read_bytes()))
        self.assertIn("127.0.0.1::8080", docker.call_args_list[0].args)
        docker.assert_called_with("stop","temporary-container")

    @patch("managed_host.local")
    @patch("managed_host.docker")
    def test_managed_container_scope(self, docker, local):
        host = ManagedHost.__new__(ManagedHost)
        host.cfg = {"cluster": "fixture", "website": "site.example.org"}
        host.checks = self.root
        docker.side_effect = ["short", "web-id", "another-cluster"]
        with self.assertRaisesRegex(RuntimeError, "unmanaged"):
            host.stop_website()
        self.assertEqual([call.args[0] for call in docker.call_args_list], ["ps", "inspect", "inspect"])
        docker.reset_mock()
        docker.side_effect = ["short", "web-id", "fixture", "", "", "new-id"]
        self.stage()
        plan = json.loads((self.root/"bundles/two"/MANIFEST).read_bytes())
        local.side_effect = [b'<head><meta name="deploypop-web" content="enabled"></head>two', b"Guide two"]
        host.replace_website(self.root/"bundles/two", plan)
        calls = [call.args for call in docker.call_args_list]
        self.assertEqual(calls[0][-1], "name=^/dp-managed-web$")
        self.assertEqual(calls[3:5], [("stop", "web-id"), ("rm", "web-id")])
        self.assertEqual(calls[5][:4], ("run", "-d", "--name", "dp-managed-web"))
        self.assertIn(plan["roles"]["website"]["image_id"], calls[5])
        self.assertEqual(local.call_args.args, (4177, "/deploy", "site.example.org"))
