"""Serial test relay. Only the disposable relay Pod holds a DNS client key."""

import socket
import socketserver
import ssl
import sys
import threading

tls = ssl.create_default_context(cafile="/dns/root.crt")
tls.load_cert_chain("/dns/client.crt", "/dns/client.key")
upstream = ("host.docker.internal", int(sys.argv[1]))
lock = threading.Lock()
stream = None


def read_exact(conn, size):
    data = bytearray()
    while len(data) < size:
        part = conn.recv(size - len(data))
        if not part:
            raise EOFError
        data.extend(part)
    return data


def read_packet(conn):
    return read_exact(conn, int.from_bytes(read_exact(conn, 2), "big"))


def forward(query):
    # One outstanding request. Retry once if CoreDNS closed the idle session.
    global stream
    with lock:
        for _ in range(2):
            try:
                if stream is None:
                    raw = socket.create_connection(upstream, timeout=2)
                    stream = tls.wrap_socket(raw, server_hostname="dns.test")
                stream.sendall(len(query).to_bytes(2, "big") + query)
                reply = read_packet(stream)
                if reply[:2] == query[:2]:
                    return reply
            except (OSError, EOFError) as error:
                print(type(error).__name__, str(error), flush=True)
            if stream is not None:
                stream.close()
                stream = None
    # SERVFAIL. Never send private lookups to another resolver.
    return query[:2] + b"\x81\x82" + query[4:]


class Datagram(socketserver.BaseRequestHandler):
    def handle(self):
        query, sock = self.request
        sock.sendto(forward(query), self.client_address)


class Stream(socketserver.BaseRequestHandler):
    def handle(self):
        self.request.settimeout(3)
        reply = forward(read_packet(self.request))
        self.request.sendall(len(reply).to_bytes(2, "big") + reply)


address = ("", 1053)
with socketserver.UDPServer(address, Datagram) as udp, socketserver.TCPServer(address, Stream) as tcp:
    threading.Thread(target=tcp.serve_forever, daemon=True).start()
    udp.serve_forever()
