"""A web server that names itself: GET / answers who it is, and GET /slow keeps the answer open, one line a second."""

import http.server
import socketserver
import sys
import threading
import time


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(f"PRIVATE-{sys.argv[1]}\n".encode())
        while self.path == "/slow":
            time.sleep(1)
            self.wfile.write(b"tick\n")
            self.wfile.flush()

    def log_message(self, *args):
        pass


class Server(http.server.ThreadingHTTPServer):
    def server_bind(self):
        # The stock one looks its own name up first, which hangs in a network without DNS.
        socketserver.TCPServer.server_bind(self)
        self.server_name, self.server_port = self.server_address[:2]


servers = []
for address in sys.argv[2:]:
    host, port = address.rsplit(":", 1)
    servers.append(Server((host, int(port)), Handler))
for server in servers[1:]:
    threading.Thread(target=server.serve_forever, daemon=True).start()
servers[0].serve_forever()
