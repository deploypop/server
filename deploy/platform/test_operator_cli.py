import unittest
from unittest.mock import patch

import operator_cli
import test_supervisor


class OperatorTest(unittest.TestCase):
    def setUp(self):
        fixture = test_supervisor.TestSwitch("test_replay_or_busy_never_stops")
        fixture.setUp()
        self.addCleanup(fixture.doCleanups)
        self.host = fixture.host
        self.host.home = fixture.home
        self.controller = fixture.c
        adapter = patch("local_host.LocalHost", return_value=self.host)
        self.addCleanup(adapter.stop)
        self.adapter = adapter.start()

    def test_only_known_verbs_and_names(self):
        for args in ([], ["deploy", "../fake"], ["check", "v"], ["deploy", "bad;v"],
                     ["prepare", "-x"], ["shell"], ["sign", "one"]):
            with self.assertRaisesRegex(RuntimeError, "invalid action"):
                operator_cli.execute(args)
        self.adapter.assert_not_called()

    def test_deploy_must_verify_the_active_release(self):
        before = operator_cli.execute(["check"])
        self.assertEqual(before["version"], "one")
        after = operator_cli.execute(["deploy", "two"])
        self.assertEqual(after["generation"], 2)
        self.assertEqual(after["status"], "verified")
        self.assertNotEqual(before["digest"], after["digest"])
        self.assertEqual(after, operator_cli.execute(["check"]))
        self.host.live = "one"
        with self.assertRaisesRegex(RuntimeError, "unhealthy"):
            operator_cli.execute(["check"])

    def test_no_receipt_for_pending_or_recovered_release(self):
        self.host.fault = "canary"
        with self.assertRaisesRegex(RuntimeError, "canary"):
            operator_cli.execute(["deploy", "two"])
        self.assertEqual(operator_cli.execute(["check"])["version"], "one")
        with self.controller.lock():
            self.controller.state["maintenance"] = True
            self.controller.note("maintenance")
        with self.assertRaisesRegex(RuntimeError, "not active"):
            operator_cli.execute(["check"])
