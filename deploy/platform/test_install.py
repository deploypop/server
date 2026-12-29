"""Offline installation tests with synthetic credentials and no Docker daemon."""
import base64
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import patch

import build_host
from managed_host import ManagedHost, validate


class RegistryTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name).resolve()
        self.home = root/"release"
        self.source = root/"source.json"
        self.address = "127.0.0.1:15000"
        self.auth = base64.b64encode(b"example:fixture:only").decode()
        self.config = {"auths": {self.address: {"auth": self.auth}}}
        self.source.write_text(json.dumps(self.config))
        self.source.chmod(0o600)
        # Simulate root ownership only for this test user's temporary files.
        lstat = Path.lstat
        def owned(path):
            info = lstat(path)
            if path.is_relative_to(root) and info.st_uid == os.getuid():
                values = list(info)
                values[stat.ST_UID] = 0
                return os.stat_result(values)
            return info
        self.enterContext(patch.object(Path, "lstat", owned))

    def test_private_config_is_scoped_to_the_registry(self):
        self.source.write_text(json.dumps(dict(self.config, credsStore="unused", Token="unrelated")))
        build_host.install_registry(self.home, self.source)
        agent = self.home/"agent.json"
        docker = self.home/"docker/config.json"
        for f in (agent, docker):
            self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o600)
        self.assertEqual(json.loads(docker.read_bytes()), self.config)
        settings = json.loads(agent.read_bytes())
        self.assertEqual(settings["Authorization"], "Basic " + self.auth)
        self.assertEqual(settings["Registry"], self.address)
        self.assertRegex(settings["Token"], r"^[0-9a-f]{64}$")
        self.assertEqual(build_host.check_registry(self.home), build_host.digest(agent))
        with self.assertRaises(FileExistsError):
            build_host.install_registry(self.home, self.source)
        docker.write_text('{"auths":{}}')
        with self.assertRaisesRegex(RuntimeError, "drift"):
            build_host.check_registry(self.home)

    def test_anonymous_install_does_not_inherit_credentials(self):
        build_host.install_registry(self.home)
        agent = json.loads((self.home/"agent.json").read_bytes())
        self.assertEqual(agent["Registry"], "127.0.0.1:5000")
        self.assertNotIn("Authorization", agent)
        self.assertEqual(json.loads((self.home/"docker/config.json").read_bytes()), {"auths": {}})
        build_host.check_registry(self.home)

    def test_invalid_credentials_do_not_create_partial_state(self):
        for addr, auth in (("registry.example:443", self.auth), ("127.0.0.1:0", self.auth),
                           ("127.0.0.1:65536", self.auth), (self.address, "!!"),
                           (self.address, base64.b64encode(b"no-password").decode())):
            self.source.write_text(json.dumps({"auths": {addr: {"auth": auth}}}))
            with self.subTest(addr=addr), self.assertRaises((ValueError, RuntimeError)):
                build_host.install_registry(self.home, self.source)
            self.assertFalse(self.home.exists())
        self.source.write_text(json.dumps({"auths": {self.address: {}, "other": {}}}))
        with self.assertRaisesRegex(RuntimeError, "one registry"):
            build_host.install_registry(self.home, self.source)

    def test_rejects_readable_or_linked_input(self):
        link = self.source.with_suffix(".link")
        link.symlink_to(self.source)
        with self.assertRaisesRegex(RuntimeError, "unsafe"):
            build_host.install_registry(self.home, link)
        self.source.chmod(0o644)
        with self.assertRaisesRegex(RuntimeError, "unsafe"):
            build_host.install_registry(self.home, self.source)
        self.assertFalse(self.home.exists())


class WorkerContextTest(unittest.TestCase):
    def setUp(self):
        self.host = ManagedHost.__new__(ManagedHost)
        self.host.cfg = dict(mode="managed-three-v1", worker_context="runtime",
                             worker_context_user="dplive", worker="a"*25, cluster="b"*25,
                             database_system="1", agent_unit="dp-agent", checks="checks-test",
                             api="api.deploypop.com", suffix="apps.deploypop.com",
                             website="hello.apps.deploypop.com", canary="demo.apps.deploypop.com",
                             canary_app="1"*36, policy_port=18081,
                             **dict.fromkeys(("postgres", "gateway", "legacy_web", "canary_sha256",
                                              "mail_key_sha256"), "a"*64))
        self.info = ("--context", "runtime", "info", "-f", "{{.Swarm.NodeID}}")
        self.volume = ("--context", "runtime", "volume", "inspect",
                       "dp-assets-00000000-0000-0000-0000-000000000001")

    @patch("managed_host.run")
    def test_only_runtime_reads_use_publisher_account(self, run):
        validate(self.host.cfg)
        for args in (self.info, self.volume):
            self.host.inventory_docker(*args)
            run.assert_called_with("/usr/sbin/runuser", "-u", "dplive", "--", "/usr/bin/docker", *args)
        self.host.inventory_docker("service", "inspect", "sample")
        run.assert_called_with("docker", "service", "inspect", "sample")
        del self.host.cfg["worker_context_user"]
        validate(self.host.cfg)
        self.host.inventory_docker(*self.info)
        run.assert_called_with("docker", *self.info)

    @patch("managed_host.run")
    def test_wrong_context_writes_and_other_volumes_rejected(self, run):
        for args in (("--context", "other", *self.info[2:]), (*self.info, "--debug"),
                     (*self.info[:-1], "{{.Name}}"), (*self.volume[:-1], "other"),
                     (*self.volume[:3], "rm", self.volume[-1])):
            with self.subTest(args=args), self.assertRaises(RuntimeError):
                self.host.inventory_docker(*args)
        run.assert_not_called()
        for override in (dict(worker_context_user="other"), dict(mode="managed-systemd-v1")):
            with self.assertRaisesRegex(RuntimeError, "context owner"):
                validate(dict(self.host.cfg, **override))
