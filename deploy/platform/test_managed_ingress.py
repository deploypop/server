import json
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase
from unittest.mock import patch, call

from bundle import MANIFEST, digest, run
from managed_host import ManagedHost


class ManagedIngress(TestCase):
    def setUp(self):
        temp = TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = root = Path(temp.name).resolve()
        self.host = ManagedHost.__new__(ManagedHost)
        self.host.home = root
        self.host.units = {}
        self.host.cfg = {"legacy_web": "f"*64, "gateway": "e"*64}
        self.folder = root/"tested"
        self.folder.mkdir()
        (self.folder/MANIFEST).write_text("fixture")
        self.inputs = ["1"*64]*7 + ["service definitions"]
        self.host.config_inputs = lambda: self.inputs
        self.plan = {"config": self.host.config()}

    @patch("managed_host.run")
    @patch("managed_host.docker")
    def test_retired_container(self, docker, system):
        legacy = self.host.cfg["legacy_web"]
        query = call("ps", "-aq", "--no-trunc", "--filter", "id="+legacy)
        gateway = call("stop", self.host.cfg["gateway"])
        for result in ("", legacy):
            docker.reset_mock()
            docker.side_effect = ["", result, "", ""]
            self.host.stop()
            self.assertEqual(docker.call_args_list[1:], [query]+([call("stop", legacy)] if result else [])+[gateway])
        docker.side_effect = ["", RuntimeError("query failed")]
        with self.assertRaisesRegex(RuntimeError, "query failed"):
            self.host.stop()

    @patch("managed_host.trusted", lambda path: path)
    def test_signed_ingress_is_limited_to_one_file_and_release(self):
        check = lambda: self.host.approved_profile(self.folder, self.plan)
        self.assertTrue(check())
        self.inputs[4] = "2"*64
        self.assertFalse(check())
        run("openssl", "genpkey", "-algorithm", "ED25519", "-out", self.root/"key")
        run("openssl", "pkey", "-in", self.root/"key", "-pubout", "-out", self.root/"platform.pub")

        def sign():
            release = digest(self.folder/MANIFEST)
            path = self.root/"ingress"/release/self.host.config()
            path.mkdir(parents=True)
            record = dict(format="deploypop.ingress.v1", release=release, version=self.folder.name,
                          previous_config=self.plan["config"], config=self.host.config(),
                          previous_caddyfile="1"*64, caddyfile=self.inputs[4])
            (path/"inventory").write_text(json.dumps(record))
            run("openssl", "pkeyutl", "-sign", "-rawin", "-inkey", self.root/"key",
                "-in", path/"inventory", "-out", path/"signature")
            return path

        path = sign()
        self.assertTrue(check())
        self.inputs[-1] = "other service definitions"
        sign()
        self.assertFalse(check())
        self.inputs[-1] = "service definitions"
        (self.folder/MANIFEST).write_text("different")
        self.assertFalse(check())
        (self.folder/MANIFEST).write_text("fixture")
        (path/"inventory").write_bytes((path/"inventory").read_bytes()+b" ")
        with self.assertRaises(RuntimeError):
            check()
