"""Read-only entry checks. No redirects, login requests, SMTP submission or ACME client."""
import hashlib
import http.client
import ipaddress
import re
import socket
import ssl
import time
from bundle import require


def hostname(value):
    require(len(value) <= 253 and re.fullmatch(
        r"(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}", value), "invalid host")
    return value


def resolve(name):
    return {a[4][0] for a in socket.getaddrinfo(name, None, type=socket.SOCK_STREAM)}


def connect(name, address, port):
    with socket.create_connection((address, port), timeout=6) as raw:
        context = ssl.create_default_context()
        return context.wrap_socket(raw, server_hostname=name)


def tls(name, address, port, dial):
    conn = dial(name, address, port)
    try:
        expiry = ssl.cert_time_to_seconds(conn.getpeercert()["notAfter"])
        require(expiry > time.time() + 86400, "certificate expires within one day")
        return conn
    except Exception:
        conn.close()
        raise


def get(name, address, path, dial, origin=False):
    client = http.client.HTTPSConnection(name, timeout=6)
    client.sock = tls(name, address, 443, dial)
    try:
        headers = {"Origin": "https://browser.invalid"} if origin else {}
        client.request("GET", path, headers=headers)
        response = client.getresponse()
        data = response.read((8 << 20) + 1)
        require(len(data) <= 8 << 20, "unexpected response size")
        return response.status, response, hashlib.sha256(data).hexdigest()
    finally:
        client.close()


def mail_transport(env, reserved, dial=connect):
    def setting(key):
        return env.get("DEPLOYPOP_" + key, "")
    require(not setting("DEV_MAIL_DIR") and not setting("TEST_API")
            and re.fullmatch("[a-fA-F0-9]{64}", setting("AUTH_KEY")) and int(setting("AUTH_KEY"), 16)
            and re.fullmatch(r"[^@\s]+@[^@\s]+", setting("MAIL_FROM"))
            and int(setting("MAIL_LIMIT")) > reserved >= 0, "mail configuration or quota")
    ses = [setting(k) for k in ("SES_ID", "SES_KEY", "SES_TEMPLATE")]
    smtp = [setting(k) for k in ("SMTP_ADDR", "SMTP_USER", "SMTP_PASSWORD")]
    if any(ses):
        require(all(ses) and not any(smtp) and int(ses[2]) > 0, "invalid SES configuration")
        host, port = "ses.tencentcloudapi.com", 443
    else:
        require(all(smtp), "missing SMTP credentials")
        host, port = smtp[0].rsplit(":", 1)
        hostname(host)
        port = int(port)
    with tls(host, host, port, dial) as conn:
        if not any(ses):
            require(conn.recv(256).startswith(b"220"), "invalid SMTP greeting")


def check(config, homepage, release, image, env, reserved, policy, *, lookup=resolve, dial=connect):
    api, site, app = [hostname(config[k]) for k in ("api", "website", "canary")]
    require(len({api, site, app}) == 3 and env.get("DEPLOYPOP_PUBLIC_API_HOST") == api,
            "wrong API or duplicate host")
    addresses = {str(ipaddress.ip_address(a)) for a in config["addresses"]}
    require(addresses and all(ipaddress.ip_address(a).is_global for a in addresses), "public ingress required")
    for name in (api, site, app):
        require(lookup(name) == addresses, "DNS mismatch")
    require(policy(app) == 204 and policy("unknown.invalid") == 403, "certificate admission mismatch")
    for address in sorted(addresses):
        require(get(api, address, "/v1/apps", dial)[0] == 401 and
                get(api, address, "/v1/apps", dial, True)[0] == 403, "API edge mismatch")
        code, _, body = get(site, address, "/", dial)
        require(code == 200 and body == homepage, "public website mismatch")
        code, response, body = get(app, address, "/", dial)
        require(code == 200 and response.getheader("X-Deploypop-Release") == release
                and response.getheader("X-Deploypop-Image") == image
                and body == config["canary_sha256"], "wrong public gateway target")
    mail_transport(env, reserved, dial)
