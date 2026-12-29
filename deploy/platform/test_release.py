import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
from pathlib import Path
import ssl
import tempfile
from threading import Thread
import unittest
import zipfile
from unittest.mock import patch

from bundle import run
import ingress
from managed_host import validate
from release_cli import execute, receive, validate_source


class Handler(BaseHTTPRequestHandler):
    def handle(self):
        try:
            super().handle()
        except ConnectionResetError:
            pass  # TLS-only probes close without an HTTP transaction.

    def log_message(self, *args):
        pass

    def do_GET(self):
        name = self.headers.get("Host")
        if name == "api.site.test" and self.path == "/v1/apps":
            self.send_response(403 if self.headers.get("Origin") else 401)
            self.end_headers()
            return
        self.send_response(200)
        if name == "demo.site.test":
            self.send_header("X-Deploypop-Release", "current")
            self.send_header("X-Deploypop-Image", "image")
        self.end_headers()
        self.wfile.write(name.encode())


class IngressTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.dir = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.dir.cleanup)
        p = Path(cls.dir.name)
        run("openssl", "req", "-x509", "-newkey", "ed25519", "-nodes",
            "-subj", "/CN=site.test", "-days", "3", "-addext", "subjectAltName=DNS:*.site.test",
            "-keyout", p/"key", "-out", p/"cert")
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(p/"cert", p/"key")
        http = ThreadingHTTPServer(("127.0.0.1",0),Handler)
        http.socket = ctx.wrap_socket(http.socket, server_side=True)
        Thread(target=http.serve_forever,daemon=True).start()
        cls.addClassCleanup(http.server_close)
        cls.addClassCleanup(http.shutdown)
        cls.port = http.server_port
        cls.context = ssl.create_default_context(cafile=str(p/"cert"))

    def dial(self, name, ip, port):
        self.assertEqual(port,443)
        with patch("ingress.ssl.create_default_context", return_value=self.context):
            return ingress.connect(name if name != "ses.tencentcloudapi.com" else "mail.site.test",
                                   "127.0.0.1", self.port)

    def setUp(self):
        self.config = dict(api="api.site.test", website="www.site.test", canary="demo.site.test",
                           addresses=["8.8.8.8"], canary_sha256=hashlib.sha256(b"demo.site.test").hexdigest())
        self.env = {"DEPLOYPOP_"+k:v for k,v in dict(PUBLIC_API_HOST=self.config["api"], MAIL_LIMIT="5",
                    MAIL_FROM="mail@site.test", AUTH_KEY="a"*64, SES_TEMPLATE="1", SES_ID="fixture",
                    SES_KEY="fixture").items()}

    def check(self, release="current", lookup=lambda n:{"8.8.8.8"}, policy=lambda n:403 if n=="unknown.invalid" else 204):
        ingress.check(self.config,hashlib.sha256(b"www.site.test").hexdigest(),release,"image",self.env,
                      4,policy,lookup=lookup,dial=self.dial)

    def test_loopback_tls(self):
        self.check()
        with self.assertRaisesRegex(RuntimeError,"DNS"):
            self.check(lookup=lambda n: {"8.8.8.8","::1"})
        with self.assertRaisesRegex(RuntimeError,"admission"):
            self.check(policy=lambda n:204)
        with self.assertRaisesRegex(RuntimeError,"target"):
            self.check("wrong")
        with self.assertRaises(ssl.SSLCertVerificationError):
            self.dial("wrong.invalid",None,443)
        self.config["canary_sha256"]="0"*64
        with self.assertRaisesRegex(RuntimeError,"target"):
            self.check()

    def test_no_mail_fallback(self):
        for key,value in (("MAIL_LIMIT","4"),("DEV_MAIL_DIR","/tmp"),("SES_TEMPLATE","0"),
                          ("SMTP_ADDR","mail.site.test:465"),("AUTH_KEY","0"*64)):
            with self.subTest(key=key), self.assertRaises(RuntimeError):
                ingress.mail_transport(dict(self.env,**{"DEPLOYPOP_"+key:value}),4,self.fail)

    def test_trust_and_transport(self):
        with self.assertRaises(ssl.SSLCertVerificationError):
            ingress.connect("api.site.test","127.0.0.1",self.port)
        with self.assertRaisesRegex(RuntimeError,"unverified|invalid action|reserved release"):
            execute(["stage","B-rescue"],None,None)

    def test_expiry(self):
        with patch("ingress.time.time",return_value=9e9), self.assertRaisesRegex(RuntimeError,"expires"):
            self.check()


class TransferTest(unittest.TestCase):
    def test_invalid_action(self):
        for args in ([],["shell"],["deploy","-x"],["prepare","../x"],["sign","A"],["check","B"]):
            with self.assertRaisesRegex(RuntimeError,"invalid action"):
                execute(args,None,None)

    def test_invalid_profile(self):
        with self.assertRaises(RuntimeError):
            validate({"mode":"isolated-vm"})

    def test_source_restrictions(self):
        with tempfile.TemporaryDirectory() as temp:
            home=Path(temp)
            (home/"sources").mkdir()
            for name in ("../bad.go","internal/auth/.env","cmd/api/id.pem","deploy/Caddyfile",
                         "internal/auth/demo_test.go","cmd/api/main.go/../bin.go"):
                path=home/"api.zip"
                with zipfile.ZipFile(path,"w") as z:
                    z.writestr(name,b"test")
                with self.assertRaisesRegex(RuntimeError,"unexpected source"):
                    validate_source(path,"api")
            for frame in (b"",b"\xff"*4, b"\0\0\x01\0x"):
                with self.assertRaises(RuntimeError):
                    receive(home,"A",io.BytesIO(frame))
                self.assertFalse((home/"sources/A").exists())
