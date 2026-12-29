import base64
import io
import json
from pathlib import Path
import socket
import tempfile
import unittest
import zipfile
from unittest.mock import patch
from urllib.parse import urlsplit

import build_host
from bundle import digest, run
from managed_host import database_endpoint, require_domain_recovery
from release_data import ReleaseData


class ThreeNodes(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()

    def test_013_migration_alone_does_not_prove_domain_recovery(self):
        with zipfile.ZipFile(self.root/"api.zip","w") as archive:
            archive.writestr("internal/postgres/migrations/013_custom_domains.sql", "fixture")
        for name in ("internal/gateway/domain.go","internal/publish/domains.go"):
            with self.assertRaisesRegex(RuntimeError,"missing custom-domain"):
                require_domain_recovery(self.root)
            with zipfile.ZipFile(self.root/"api.zip","a") as archive:
                archive.writestr(name,"fixture")
        require_domain_recovery(self.root)

    def test_socket_checks_exact_bind_and_network(self):
        with socket.socket(socket.AF_UNIX) as sock:
            sock.bind(str(self.root/".s.PGSQL.5432"))
            url = urlsplit("postgres://owner@/app?sslmode=disable&host="+str(self.root))
            mounts = json.dumps([dict(Type="bind",Source=str(self.root),Destination="/var/run/postgresql")])
            with patch("managed_host.docker", side_effect=[mounts,"none"]):
                database_endpoint(url, "pinned")
            for replies in ([mounts,"bridge"],["[]","none"]):
                with patch("managed_host.docker", side_effect=replies), self.assertRaises(RuntimeError):
                    database_endpoint(url, "pinned")
            for extra in ("&host=/tmp","&port=5433","&user=other","&options=other"):
                with self.assertRaises(RuntimeError):
                    database_endpoint(urlsplit(url.geturl()+extra), "pinned")

    def test_restore_cannot_address_source(self):
        obj = ReleaseData()
        obj.cfg = {"postgres":"source"}
        obj.shadow_name = "dp_verify_"+"a"*32
        obj.shadow_id = "source"
        with self.assertRaises(RuntimeError):
            obj.database_container(obj.shadow_name)
        obj.shadow_id = "scratch"
        with self.assertRaises(RuntimeError):
            obj.database_container("different")
        self.assertEqual(obj.database_container(obj.shadow_name),"scratch")

    def test_worker_only_accepts_bounded_actions(self):
        for req in (dict(op="build", role="../api", size=1),dict(op="build",size=26<<20),
                    dict(op="stop",size=2),dict(op="shell",size=0),dict(op="activate",size=5)):
            with self.assertRaises(RuntimeError):
                build_host.execute(req, io.BytesIO(b"x"[:req["size"]]), self.root)

    def test_worker_verifies_own_signature_and_agent(self):
        key = self.root/"signer"
        run("openssl","genpkey","-algorithm","ed25519","-out",key)
        run("openssl","pkey","-in",key,"-pubout","-out",self.root/"platform.pub")
        doc = self.root/"doc"
        import os
        doc.write_text(json.dumps(dict(format=1,architecture=os.uname().machine,
                                       roles={"build-agent":{"sha256":digest(key)}})))
        sig = self.root/"sig"
        run("openssl","pkeyutl","-inkey",key,"-sign","-rawin","-in",doc,"-out",sig)
        req = dict(op="activate",size=1,manifest=base64.b64encode(doc.read_bytes()).decode())
        with patch.object(build_host,"HOME",self.root), patch.object(build_host,"run") as system:
            for signature in (bytes(64),sig.read_bytes()):
                req["signature"] = base64.b64encode(signature).decode()
                with self.assertRaises(RuntimeError):
                    build_host.execute(req,io.BytesIO(b"x"),self.root)
            system.assert_not_called()
