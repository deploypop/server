import copy
import unittest
import uuid

import volume


def plan(count):
    def ident():
        return str(uuid.uuid4())

    return dict(
        service=ident(),
        volume=ident(),
        fs=ident(),
        registry="registry.invalid",
        port=18888,
        route=dict(
            Operation=ident(),
            App=ident(),
            Release=ident(),
            IP="10.20.4.8",
            Digest="sha256:" + "a" * 64,
        ),
        attachment="uploads",
        sqlite="orders.db",
        mib=256,
        nodes={
            "node" + str(i): dict(ip="10.2.0." + str(i + 1), pool="data")
            for i in range(count)
        },
    )


class VolumeTest(unittest.TestCase):
    def test_topology(self):
        for count in [1, 2, 3, 4, 5, 7, 11, 15]:
            p = plan(count)
            commands = list(volume.provision(p))
            self.assertEqual(
                [c[-1] for c in commands if c[-2].endswith("minimum-redundancy")],
                [str(count // 2 + 1)],
            )
            self.assertEqual(len([c for c in commands if c[0] == "resource"]), count)
            self.assertEqual(
                len(volume.endpoint(p, "ca", "cert", "key")["Addresses"]), count
            )
            self.assertNotIn("--force", str(commands))
            self.assertIn("drbd-configured.target", str(volume.units(p)))
        p["nodes"]["node0"]["storage_only"] = True
        self.assertNotIn("node0", volume.release(p))
        self.assertIn("node0", str(list(volume.provision(p))))
        p["nodes"]["node0"] = {"ip": "10.0.0.2", "witness": True}
        with self.assertRaises(ValueError):
            list(volume.provision(p))

    def test_wrong_binding(self):
        for key, value in [
            ("volume", "../dev"),
            ("fs", ""),
            ("registry", "bad,option"),
            ("port", 22),
            ("attachment", "../etc"),
            ("sqlite", "dir/file.db"),
        ]:
            with self.assertRaises(ValueError):
                volume.units({**plan(1), key: value})
        p = plan(2)
        p["nodes"]["node1"]["ip"] = p["nodes"]["node0"]["ip"]
        with self.assertRaises(ValueError):
            volume.release(p)

    def test_live_policy(self):
        p = plan(3)
        state = [
            {
                "name": volume.resource(p),
                "role": "Primary",
                "suspended": False,
                "devices": [{"volume": 0, "quorum": True, "disk-state": "UpToDate"}],
                "connections": [{"name": "node1"}, {"name": "node2"}],
            }
        ]
        cfg = (
            "quorum majority;\nquorum-minimum-redundancy 2;\non-no-quorum io-error;\n"
            "on-no-data-accessible io-error;\nauto-promote no;\ndisk-flushes yes;\nmd-flushes yes;\n"
            + "protocol C;\nallow-two-primaries no;\n" * 2
        )
        volume.verify_policy(p, "node0", state, cfg)
        for key, value in [
            ("role", "Secondary"),
            ("suspended", True),
            ("connections", []),
            ("quorum", False),
            ("disk-state", "Inconsistent"),
        ]:
            bad = copy.deepcopy(state)
            (bad[0] if key in bad[0] else bad[0]["devices"][0])[key] = value
            with self.assertRaises(ValueError):
                volume.verify_policy(p, "node0", bad, cfg)
        for old, new in [
            ("protocol C", "protocol A"),
            ("redundancy 2", "redundancy 1"),
            ("primaries no", "primaries yes"),
            ("flushes yes", "flushes no"),
        ]:
            with self.assertRaises(ValueError):
                volume.verify_policy(p, "node0", state, cfg.replace(old, new, 1))

    def test_missed_promotion_requires_idle_synchronized_majority(self):
        for count in (1, 2, 3, 4, 5, 15):
            p = plan(count)
            res = volume.resource(p)
            dev = {"volume": 0, "disk-state": "UpToDate", "open": False, "quorum": True}
            peers = [
                {"name": name, "peer-role": "Secondary", "connection-state": "Connected",
                 "peer_devices": [{"peer-disk-state": "UpToDate"}]}
                for name in p["nodes"] if name != "node0"
            ]
            state = [{"name": res, "role": "Secondary", "suspended": False,
                      "devices": [dev], "connections": peers}]
            for key, value in (("open", True), ("quorum", False), ("disk-state", "Outdated")):
                old, dev[key] = dev[key], value
                self.assertFalse(volume.can_retry(p, "node0", state))
                dev[key] = old
            if peers:
                peers[0]["peer-role"] = "Primary"
                self.assertFalse(volume.can_retry(p, "node0", state))
                peers[0]["peer-role"] = "Secondary"
            self.assertTrue(volume.can_retry(p, "node0", state))
            for lost, peer in enumerate(peers, 1):
                peer["connection-state"] = "Connecting"
                self.assertEqual(volume.can_retry(p, "node0", state), count - lost > count // 2)

    def test_retry_uses_existing_target_only_if_drbd_allows(self):
        from unittest.mock import patch
        p = plan(1)
        res = volume.resource(p)
        for allowed in ("yes", "no"):
            event = f"exists resource name:{res} may_promote:{allowed}"
            with patch.object(volume, "can_retry", return_value=True), patch.object(
                volume, "run", side_effect=["[]", "inactive", event, ""]
            ) as run:
                volume.retry(p)
                if allowed == "yes":
                    run.assert_called_with("systemctl", "--no-block", "--job-mode=fail",
                                           "start", "drbd-services@" + res + ".target")
                else:
                    self.assertEqual(run.call_count, 3)
