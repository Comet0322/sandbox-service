"""Serves the responses internal/api renders (SDK_FIXTURES, written by
`go test -run TestWriteSDKFixtures ./internal/api`) on 127.0.0.1:PORT, for
contract.py in fake mode. A request matches a fixture by method and path;
every sandbox and snapshot id in a path is the fixture's, and any port
answers the endpoint fixture. Unmatched requests are 404 and logged.

    python3 fake_server.py fixtures.json 18190
"""

import json
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def main() -> None:
    fixtures = json.load(open(sys.argv[1]))
    port = int(sys.argv[2])
    routes = []
    for f in fixtures:
        pattern = re.escape(f["path"]).replace(re.escape("{port}"), r"\d+")
        routes.append((f["method"], re.compile("^" + pattern + "$"), f))

    class Handler(BaseHTTPRequestHandler):
        def handle_any(self) -> None:
            n = int(self.headers.get("Content-Length") or 0)
            if n:
                self.rfile.read(n)
            path = self.path.split("?", 1)[0]
            for method, rx, f in routes:
                if method == self.command and rx.match(path):
                    body = json.dumps(f["body"]).encode() if f.get("body") is not None else b""
                    self.send_response(f["status"])
                    if body:
                        self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
            sys.stderr.write(f"fake: no fixture for {self.command} {path}\n")
            body = b'{"code":"NOT_FOUND","message":"no fixture"}'
            self.send_response(404)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        do_GET = do_POST = do_PATCH = do_DELETE = do_PUT = handle_any

        def log_message(self, *args) -> None:  # quiet
            pass

    ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()


if __name__ == "__main__":
    main()
