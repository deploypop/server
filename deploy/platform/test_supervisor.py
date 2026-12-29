import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from bundle import MANIFEST, digest
from supervisor import Supervisor, EMPTY


class Host:
    def __init__(self):
        self.schema = []
        self.live = None
        self.stops = 0
        self.busy = False
        self.fault = None

    def history(self):
        return self.schema

    def stop(self):
        self.live = None
        self.stops += 1

    def start(self, folder, plan):
        self.live = folder.name
        if self.fault == "interrupt":
            self.fault = None
            raise KeyboardInterrupt()

    def check(self, folder, plan):
        if self.live != folder.name or self.schema != plan["history"]:
            raise RuntimeError("unhealthy")

    def canary(self):
        if self.fault == "canary":
            raise RuntimeError("bad canary")

    def snapshot(self, generation, target, rollback):
        if self.fault == "snapshot":
            raise RuntimeError("copy failed")

    def idle(self):
        if self.busy:
            raise RuntimeError("busy")

    def migrate(self, folder, plan):
        self.schema = plan["history"]

    def preload(self, folder, plan):
        pass


class TestSwitch(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name)
        self.host = Host()
        self.c = Supervisor(self.home, self.host)
        fake = patch("supervisor.check_manifest", lambda folder, _: json.loads((folder/MANIFEST).read_bytes()))
        fake.start()
        self.addCleanup(fake.stop)
        self.v1 = self.release("one", 1, EMPTY, ["a"])
        self.c.apply("one")
        self.release("two", 2, self.v1, ["a"])

    def release(self, name, generation, parent, history, **extra):
        folder = self.home / "bundles" / name
        folder.mkdir(parents=True)
        manifest = folder / MANIFEST
        manifest.write_text(json.dumps(dict(generation=generation, parent=parent, history=history,
                                            architecture=os.uname().machine, **extra)))
        return digest(manifest)

    def test_remote_restore_failure_precedes_freeze(self):
        self.host.remote = object()
        self.host.fault = "snapshot"
        stops = self.host.stops
        with self.assertRaisesRegex(RuntimeError, "copy failed"):
            self.c.apply("two")
        self.assertEqual(self.host.stops, stops)
        self.assertEqual(self.host.live, "one")
        with self.c.lock():
            self.assertIsNone(self.c.state["pending"])
            self.assertEqual(self.c.state["generation"], 1)

    def test_replay_or_busy_never_stops(self):
        stops = self.host.stops
        self.host.busy = True
        for name in ["../bad", "one", "two"]:
            with self.assertRaises(RuntimeError):
                self.c.apply(name)
        self.assertEqual(self.host.stops, stops)

    def test_failed_probe_restores_prior_once(self):
        self.host.fault = "canary"
        with self.assertRaisesRegex(RuntimeError, "canary"):
            self.c.apply("two")
        self.assertEqual(self.host.live, "one")
        with self.assertRaisesRegex(RuntimeError, "stale"):
            self.c.apply("two")

    def test_failed_snapshot_never_migrates(self):
        self.host.fault = "snapshot"
        with self.assertRaisesRegex(RuntimeError, "copy"):
            self.c.apply("two")
        self.assertEqual(self.host.live, "one")

    def test_interruption_after_migration(self):
        target = self.release("new", 2, self.v1, ["a", "b"])
        with self.assertRaisesRegex(RuntimeError, "compatible"):
            self.c.apply("new")
        self.release("rescue", 2, self.v1, ["a", "b"], recovery_for=target)
        self.host.fault = "interrupt"
        with self.assertRaises(KeyboardInterrupt):
            self.c.apply("new", "rescue")
        Supervisor(self.home, self.host).tick()
        self.assertEqual(self.host.live, "rescue")
        self.assertEqual(self.host.schema, ["a", "b"])

    def test_schema_mismatch_freezes_then_recovers(self):
        self.host.schema = ["unknown"]
        with self.assertRaises(RuntimeError):
            self.c.tick()
        self.assertIsNone(self.host.live)
        self.host.schema = ["a"]
        self.c.tick()
        self.assertEqual(self.host.live, "one")

    def test_corrupt_current_uses_previous(self):
        self.c.apply("two")
        (self.home/"bundles"/"two"/MANIFEST).write_text("{}")
        self.c.tick()
        self.assertEqual(self.host.live, "one")

    def test_maintenance_can_use_restored_previous_when_current_is_missing(self):
        self.c.apply("two")
        current = self.home/"bundles"/"two"/MANIFEST
        current.unlink()
        self.host.schema = ["unknown"]
        with self.assertRaises(RuntimeError):
            self.c.tick()
        self.host.schema = ["a"]
        self.c.tick()
        self.assertEqual(self.host.live, "one")
        self.assertFalse(self.c.state["maintenance"])

    def test_rollback_without_previous_does_not_stop(self):
        with self.c.lock(), self.assertRaisesRegex(RuntimeError, "no previous"):
            self.c.recover(previous=True)
        self.assertEqual(self.host.live, "one")


class SignedBuilderSwitch(unittest.TestCase):
    def test_profile_change_is_bound_to_signed_executable_and_rollback(self):
        from bundle import ROLES, run

        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            key = home / "test-key"
            run("openssl", "genpkey", "-algorithm", "ed25519", "-out", key)
            run("openssl", "pkey", "-in", key, "-pubout", "-out", home / "platform.pub")

            def signed(name, parent, generation, builder):
                folder = home / "bundles" / name
                folder.mkdir(parents=True)
                roles = {}
                for role in ROLES:
                    artifact = folder / role
                    artifact.write_bytes(builder if role == "build-agent" else role.encode())
                    roles[role] = {"sha256": digest(artifact)}
                plan = dict(format=1, generation=generation, parent=parent, roles=roles,
                            history=["same"], architecture=os.uname().machine, config="fixed")
                manifest = folder / MANIFEST
                manifest.write_text(json.dumps(plan, sort_keys=True))
                run("openssl", "pkeyutl", "-sign", "-rawin", "-inkey", key,
                    "-in", manifest, "-out", folder / "signature")
                return digest(manifest)

            host = Host()
            c = Supervisor(home, host)
            before = signed("offline", EMPTY, 1, b"offline builder")
            c.apply("offline")
            signed("hosted", before, 2, b"hosted builder")
            artifact = home / "bundles" / "hosted" / "build-agent"
            artifact.write_bytes(b"unapproved builder")
            with self.assertRaisesRegex(RuntimeError, "damaged artifact"):
                c.apply("hosted")
            self.assertEqual(host.live, "offline")
            artifact.write_bytes(b"hosted builder")
            c.apply("hosted")
            self.assertEqual(host.live, "hosted")
            with c.lock():
                self.assertEqual(c.load(c.state["previous"])[1]["config"], "fixed")
                c.recover(previous=True)
                self.assertEqual(c.state["active"]["digest"], before)
            self.assertEqual(host.live, "offline")
