"""Compare the same cluster DNS questions from one Linux test Pod."""

import base64
import http.client
import os
import socket
import ssl
import statistics
import struct
import sys
import time


def question(name, kind):
    labels = b"".join(bytes([len(part)]) + part.encode() for part in name.split("."))
    header = os.urandom(2) + struct.pack("!5H", 256, 1, 0, 0, 0)
    return header + labels + struct.pack("!BHH", 0, kind, 1)


def record_name(data, offset):
    labels = []
    end = None
    for _ in range(128):
        size = data[offset]
        if size == 0:
            return ".".join(labels), end or offset + 1
        if size >= 192:
            end = end or offset + 2
            offset = struct.unpack_from("!H", data, offset)[0] & 16383
        else:
            labels.append(data[offset + 1:offset + 1 + size].decode())
            offset += size + 1
    raise ValueError("invalid DNS name")


def resolve(server, name, kind=1, tcp=False):
    packet = question(name, kind)
    if hasattr(server, "read"):
        # Optional Windows measurement over an established, authenticated stream.
        server.write(len(packet).to_bytes(2, "big") + packet)
        server.flush()
        data = server.read(int.from_bytes(server.read(2), "big"))
        return decode(packet, data, kind)
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM if tcp else socket.SOCK_DGRAM) as s:
        s.settimeout(4)
        s.connect(server)
        if tcp:
            s.sendall(len(packet).to_bytes(2, "big") + packet)
            size = int.from_bytes(s.recv(2, socket.MSG_WAITALL), "big")
            data = s.recv(size, socket.MSG_WAITALL)
        else:
            s.send(packet)
            data = s.recv(4096)
    return decode(packet, data, kind)


def decode(packet, data, kind):
    assert data[:2] == packet[:2] and data[2] & 128
    status = data[3] & 15
    records = set()
    offset = record_name(data, 12)[1] + 4
    for _ in range(int.from_bytes(data[6:8], "big")):
        offset = record_name(data, offset)[1]
        rr, _, _, length = struct.unpack_from("!HHIH", data, offset)
        offset += 10
        if rr == 1:
            records.add(socket.inet_ntoa(data[offset:offset + length]))
        elif rr == 5 and kind == 5:
            records.add(record_name(data, offset)[0])
        elif rr == 33:
            port = int.from_bytes(data[offset + 4:offset + 6], "big")
            records.add((port, record_name(data, offset + 6)[0]))
        offset += length
    return status, records


def check(server, name, kind, expected, tcp=False):
    actual = resolve(server, name, kind, tcp)
    assert actual == expected, (server, name, kind, actual, expected)
    return actual[1]


def sample(servers, name, vip):
    # Alternate the order. Include wire time and decoding, exclude kubectl startup.
    for _ in range(3):
        samples = {server: [] for server in servers}
        for i in range(100):
            for server in servers if i % 2 else reversed(servers):
                start = time.perf_counter_ns()
                check(server, name, 1, (0, {vip}))
                samples[server].append((time.perf_counter_ns() - start) / 1e6)
        for server, times in samples.items():
            label = server if isinstance(server, tuple) else "Windows loopback"
            print(label, "100 A lookups, median %.3f ms, p95 %.3f ms" %
                  (statistics.median(times), sorted(times)[94]))


def main():
    if not __debug__:
        raise RuntimeError("Run the probe with assertions enabled")
    name = "web.default.svc.cluster.local"
    if sys.argv[1] == "loopback":
        directory, port, vip = sys.argv[2:]
        ctx = ssl.create_default_context(cafile=directory + "/root.crt")
        ctx.load_cert_chain(directory + "/client.crt", directory + "/client.key")
        with socket.create_connection(("127.0.0.1", int(port)), 3) as raw:
            with ctx.wrap_socket(raw, server_hostname="dns.test") as channel:
                with channel.makefile("rwb") as stream:
                    sample([stream], name, vip)
        return
    mode, dns, relay, vip, pod, port, ca = sys.argv[1:]
    direct = "direct.default.svc.cluster.local"
    baseline = (dns, 53)
    candidate = (relay, 1053)
    if mode == "isolation":
        check(baseline, name, 1, (3, set()))
        try:
            with socket.create_connection(candidate, 1):
                raise AssertionError("other lab reached the private relay")
        except (TimeoutError, ConnectionRefusedError):
            pass
        # Establish server trust, then require rejection without a client key.
        ctx = ssl.create_default_context(cadata=base64.b64decode(ca).decode())
        with socket.create_connection(("host.docker.internal", int(port)), 3) as raw:
            try:
                with ctx.wrap_socket(raw, server_hostname="dns.test") as channel:
                    q = question(name, 1)
                    channel.sendall(len(q).to_bytes(2, "big") + q)
                    channel.recv(2)
                    raise AssertionError("missing client certificate alert")
            except ssl.SSLCertVerificationError:
                raise
            except ssl.SSLError as err:
                assert err.reason == "TLSV13_ALERT_CERTIFICATE_REQUIRED", err
                print("Client without DNS certificate rejected", err.reason)
        return
    if mode == "offline":
        check(baseline, name, 1, (0, {vip}))
        check(candidate, name, 1, (2, set()))
        return
    if mode == "manual":
        manual = "manual.default.svc.cluster.local"
        check(baseline, manual, 1, (3, set()))
        check(candidate, manual, 1, (0, {"192.0.2.10"}))
        print("Selectorless headless Service: winKube NXDOMAIN, CoreDNS 192.0.2.10")
        return
    if mode == "drained":
        # Observe each resolver independently during the same readiness transition.
        pending = {baseline, candidate}
        start = time.monotonic()
        while pending and time.monotonic() - start < 15:
            for server in tuple(pending):
                status, values = resolve(server, direct)
                if status in (0, 3) and not values:
                    print(server, "first empty answer at %.2f s" % (time.monotonic() - start))
                    pending.remove(server)
                else:
                    assert (status, values) == (0, {pod}), (server, status, values)
            time.sleep(0.1)
        assert not pending, pending
        return
    for server in (baseline, candidate):
        if mode == "removed":
            check(server, name, 1, (3, set()))
            continue
        address, = check(server, name, 1, (0, {vip}))
        check(server, name, 1, (0, {vip}), tcp=True)
        check(server, direct, 1, (0, {pod}))
        check(server, "_http._tcp." + name, 33, (0, {(8080, name)}))
        check(server, "alias.default.svc.cluster.local", 5, (0, {name}))
        check(server, "absent.default.svc.cluster.local", 1, (3, set()))
        check(server, pod.replace(".", "-") + ".default.pod.cluster.local", 1, (0, {pod}))
        conn = http.client.HTTPConnection(address, 8080, timeout=3)
        conn.request("GET", "/")
        assert conn.getresponse().status == 200
        conn.close()
    if mode == "sample":
        sample([baseline, candidate], name, vip)
        # Prime both headless records immediately before the readiness transition.
        for server in (baseline, candidate):
            check(server, direct, 1, (0, {pod}))


main()
