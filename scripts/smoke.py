"""Exercise the real API and migration binaries against the test cluster."""
import os
import signal
import socket
import subprocess
import time
from http.client import HTTPConnection


def expect(path, status):
    limit = time.monotonic() + 8
    while True:
        connection = HTTPConnection("127.0.0.1", port, timeout=3)
        try:
            connection.request("GET", path)
            response = connection.getresponse()
            assert response.status == status, (path, response.status)
            print(path, status, response.read().decode().strip(), flush=True)
            return
        except ConnectionRefusedError:
            if api.poll() is not None or time.monotonic() >= limit:
                raise
            time.sleep(0.05)
        finally:
            connection.close()


root = os.environ["DEPLOYPOP_TEST_SOCKET"]
assert root.startswith("/tmp/deploypop-test.")
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
os.mkdir(root + "/mail", 0o700)
env = dict(os.environ, DEPLOYPOP_DEV_MAIL_DIR=root + "/mail", DEPLOYPOP_LISTEN_ADDR=f"127.0.0.1:{port}",
           DEPLOYPOP_DATABASE_URL=f"postgres://deploypop_test@/deploypop_smoke?sslmode=disable&host={root}")
api = subprocess.Popen(["bin/api"], env=env)
try:
    expect("/healthz", 200)
    expect("/readyz", 503)
    subprocess.run(["bin/migrate"], env=env, check=True)
    subprocess.run(["bin/migrate"], env=env, check=True)
    expect("/readyz", 200)
    subprocess.run([env["PG_BIN"] + "/pg_ctl", "-D", root + "/data", "-m", "fast", "-w", "stop"], check=True)
    expect("/readyz", 503)
    expect("/healthz", 200)
finally:
    api.send_signal(signal.SIGTERM)
    try:
        assert api.wait(timeout=15) == 0
    except subprocess.TimeoutExpired:
        api.kill()
        api.wait()
        raise
