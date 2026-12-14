#!/usr/bin/env python3
"""A local stand-in for GitHub Releases over HTTPS, for scripts/test-install.sh.

  fake-releases.py ROOT HTTPS_PORT HTTP_PORT CERT KEY

ROOT/<tag>/<file> are release assets. Routes, mirroring github.com:
  /r/releases/latest                 302 -> /r/releases/tag/<tag> (tags are
                                     popped from ROOT/latest, one per request,
                                     the last one sticks)
  /r/releases/download/<tag>/<file>  302 -> /objects/<tag>/<file> (like the
                                     redirect to GitHub's asset host)
  /objects/<tag>/<file>              the file
  /downgrade/releases/...            the same, but redirecting to plain HTTP
                                     on HTTP_PORT (which serves /objects too)
Every request path is appended to ROOT/requests.log.
"""
import http.server, os, ssl, sys, threading

root, https_port, http_port, cert, key = sys.argv[1], int(sys.argv[2]), int(sys.argv[3]), sys.argv[4], sys.argv[5]
lock = threading.Lock()


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def redirect(self, to):
        self.send_response(302)
        self.send_header("Location", to)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def do_HEAD(self):
        self.do_GET()

    def do_GET(self):
        with lock:
            with open(os.path.join(root, "requests.log"), "a") as f:
                f.write(self.path + "\n")
        parts = self.path.strip("/").split("/")
        if len(parts) >= 3 and parts[0] in ("r", "downgrade") and parts[1] == "releases":
            prefix = "" if parts[0] == "r" else f"http://127.0.0.1:{http_port}"
            if parts[2:] == ["latest"]:
                with lock:
                    p = os.path.join(root, "latest")
                    tags = open(p).read().split()
                    if len(tags) > 1:
                        open(p, "w").write("\n".join(tags[1:]) + "\n")
                return self.redirect(f"{prefix}/{parts[0]}/releases/tag/{tags[0]}")
            if parts[2] == "tag":
                return self.reply(200, b"release page")
            if parts[2] == "download" and len(parts) == 5:
                return self.redirect(f"{prefix}/objects/{parts[3]}/{parts[4]}")
        if len(parts) == 3 and parts[0] == "objects" and ".." not in parts:
            path = os.path.join(root, parts[1], parts[2])
            if os.path.isfile(path):
                return self.reply(200, open(path, "rb").read())
        self.reply(404, b"not found")

    def reply(self, code, body):
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)


def serve(port, tls):
    srv = http.server.ThreadingHTTPServer(("127.0.0.1", port), Handler)
    if tls:
        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(cert, key)
        srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
    srv.serve_forever()


threading.Thread(target=serve, args=(http_port, False), daemon=True).start()
print("ready", flush=True)
serve(https_port, True)
