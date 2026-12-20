"""Linux smoke test. Run python3 hack/gateway-isolation-test.py PATH_TO_AXIS.

Requires strace, openssl and loopback sockets. No running provider needed.
"""

import http.server
import json
from pathlib import Path
import ssl
import subprocess
import sys
import tempfile
import threading


class Fixture(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'{"data":[{"id":"fixture"}]}')

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b'data: {"choices":[{"delta":{"content":"ok"}}]}\n\ndata: [DONE]\n\n')


def observe(directory, command, port):
    log = directory / "calls"
    env = dict(HOME=str(directory), AXIS_HOME=str(directory / ".axis"),
               SSL_CERT_FILE=str(directory / "cert"), SSL_CERT_DIR=str(directory / "empty"),
               PATH="/usr/bin:/bin", AXIS_CORTEX_URL="http://127.0.0.1:1/mcp",
               OLLAMA_HOST="http://127.0.0.1:1")
    proc = subprocess.run(
        ["strace", "-f", "-s", "512", "-o", str(log), "-e",
         "trace=open,openat,connect,sendto,sendmsg,execve,execveat", *command],
        cwd=directory, env=env, capture_output=True, timeout=15)
    events = set()
    launches = 0
    for line in log.read_text().splitlines():
        if "execve(" in line or "execveat(" in line:
            launches += 1
        if ("openat(" in line or "open(" in line) and any(
                name in line for name in ("nodes.yaml", "ai.yaml", "AGENTS.md")):
            events.add("config")
        if any(call in line for call in ("connect(", "sendto(", "sendmsg(")):
            if f"htons({port})" in line and '"127.0.0.1"' in line:
                events.add("fixture")
            else:
                events.add("other")
    if launches > 1:
        events.add("spawn")
    return proc, events


def run(directory, server, binary):
    config = directory / ".axis"
    config.mkdir()
    (directory / "empty").mkdir()
    for name in ("nodes.yaml", "ai.yaml"):
        (config / name).write_text("{}\n")
    (directory / "AGENTS.md").write_text("fixture")
    port = server.server_port
    control = 'import socket,subprocess;open(".axis/nodes.yaml").close();socket.socket().connect_ex(("127.0.0.1",1));subprocess.run(["/bin/true"],check=True)'
    result, observed = observe(directory, [sys.executable, "-c", control], port)
    if result.returncode or observed != {"other", "config", "spawn"}:
        raise RuntimeError(f"observer positive control failed {observed}")
    for extra, expected, allowed in [([], 0, {"fixture"}), (["--live"], 1, set())]:
        args = [binary, "agent", "-p", "--format", "json", "--model", "fixture",
                "--gateway", f"https://127.0.0.1:{port}", *extra, "test"]
        result, observed = observe(directory, args, port)
        if result.returncode != expected or observed != allowed:
            raise RuntimeError(f"exit {result.returncode}, observed {observed}")
        if json.loads(result.stdout)["ok"] != (expected == 0):
            raise RuntimeError("unexpected response")
    print("PASS positive control, gateway-only success and rejected flags")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp, http.server.HTTPServer(("127.0.0.1", 0), Fixture) as srv:
        root = Path(tmp)
        subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
                        "-keyout", "key", "-out", "cert", "-days", "1", "-subj",
                        "/CN=localhost", "-addext", "subjectAltName=IP:127.0.0.1"],
                       check=True, cwd=root, capture_output=True)
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(root / "cert", root / "key")
        srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        run(root, srv, str(Path(sys.argv[1]).resolve()))
