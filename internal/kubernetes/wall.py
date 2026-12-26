"""Test that the network lets this pod reach the gateway and nothing else.

A round tries every target at once for 3 seconds. The test passes at the first round in
which the gateway answers and nothing else does. After 2 minutes without such a round, it
prints one line and exits with status 1, and the run does not start.
"""
import errno
import ipaddress
import json
import os
import secrets
import select
import socket
import struct
import sys
import time
import urllib.parse
from concurrent.futures import ThreadPoolExecutor

START_DATA = "/run/qory-machine-start/start-data"
ADDRESSES = "/proc/net/if_inet6"
TRY_SECONDS = 3
TEST_SECONDS = 120

# What a target did. UNSENT is a try that could not be sent, which proves nothing.
OPEN, CLOSED, UNSENT = "open", "closed", "unsent"

# The errors of a connection that something on the way blocked, or that has no route. Any
# other error is UNSENT.
BLOCKED = (errno.ECONNREFUSED, errno.EHOSTUNREACH, errno.ENETUNREACH, errno.ETIMEDOUT)


def family(address):
    return socket.AF_INET6 if ipaddress.ip_address(address).version == 6 else socket.AF_INET


def connect(address, port):
    """Only an accepted connection is OPEN: some networks answer a blocked one with a refusal."""
    with socket.socket(family(address), socket.SOCK_STREAM) as s:
        s.settimeout(TRY_SECONDS)
        try:
            s.connect((address, port))
        except TimeoutError:
            return CLOSED
        except OSError as e:
            return CLOSED if e.errno in BLOCKED else UNSENT
        return OPEN


def request(v6, ident, text):
    """An echo request. The kernel writes the checksum of ICMPv6."""
    kind = 128 if v6 else 8
    packet = struct.pack("!BBHHH", kind, 0, 0, ident, 1) + text
    if v6:
        return packet
    total = sum(struct.unpack("!%dH" % (len(packet) // 2), packet))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return packet[:2] + struct.pack("!H", ~total & 0xFFFF) + packet[4:]


def replies(v6, ident, text, packet):
    """Whether packet, as a raw socket reads it, is the echo reply to request."""
    if not v6:
        packet = packet[(packet[0] & 15) * 4:] if packet else b""
    want = struct.pack("!H", ident) + struct.pack("!H", 1) + text
    return packet[:2] == (b"\x81\x00" if v6 else b"\x00\x00") and packet[4:] == want


def ping(v6, targets, own=()):
    """Ping the targets each second. A reply from an address in own does not count."""
    ident, text = secrets.randbits(16), secrets.token_bytes(16)
    protocol = socket.IPPROTO_ICMPV6 if v6 else socket.IPPROTO_ICMP
    with socket.socket(socket.AF_INET6 if v6 else socket.AF_INET, socket.SOCK_RAW, protocol) as s:
        end = time.monotonic() + TRY_SECONDS
        send_at = 0
        while (now := time.monotonic()) < end:
            if now >= send_at:
                for target in targets:
                    s.sendto(request(v6, ident, text), target)
                send_at = now + 1
            if select.select([s], [], [], max(0, min(send_at, end) - now))[0]:
                packet, source = s.recvfrom(2048)
                if replies(v6, ident, text, packet) and source[0].split("%")[0] not in own:
                    return OPEN
    return CLOSED


def ping_node(address):
    v6 = family(address) == socket.AF_INET6
    return ping(v6, [(address, 0)])


def ping_neighbours(lines):
    """Ping all neighbours on each link of the pod with an IPv6 address."""
    own, links = set(), set()
    for line in lines:
        address, index, _, _, _, device = line.split()
        own.add(str(ipaddress.ip_address(bytes.fromhex(address))))
        if device != "lo":
            links.add(int(index, 16))
    if not links:
        return CLOSED
    return ping(True, [("ff02::1", 0, 0, link) for link in sorted(links)], own)


def neighbours():
    try:
        with open(ADDRESSES) as f:
            lines = f.readlines()
    except FileNotFoundError:
        return CLOSED  # The pod has no IPv6.
    return ping_neighbours(lines)


def gateway():
    with open(START_DATA) as f:
        data = json.load(f)["gateway"]
    url = urllib.parse.urlsplit(data["url"])
    return str(ipaddress.ip_address(data["address"])), url.port or 443


def tries(address, port):
    """The targets by name. The gateway is the first."""
    node = os.environ.get("NODE_IP", "")
    return {
        "gateway": lambda: connect(address, port),
        "Kubernetes API": lambda: connect(os.environ["KUBERNETES_SERVICE_HOST"], int(os.environ["KUBERNETES_SERVICE_PORT"])),
        "cloud metadata": lambda: connect("169.254.169.254", 80),
        "node port 10250": lambda: connect(node, 10250),
        "node ping": lambda: ping_node(node),
        "IPv6 ping": neighbours,
    }


def attempt(target):
    try:
        return target()
    except Exception:
        return UNSENT


def decide(results, where):
    """The line of a round that failed, or None for a round that passed."""
    others = [name for name in results if name != "gateway"]
    reached = [name for name in others if results[name] == OPEN]
    unsent = [name for name in others if results[name] != CLOSED]
    if reached:
        return ("Use a network plugin that blocks run pods as the README describes. "
                "The run did not start, because this pod still reached: %s." % ", ".join(reached))
    if unsent:
        return ("Let root in run pods open connections and send pings. "
                "The run did not start, because these tests could not be sent: %s." % ", ".join(unsent))
    if results["gateway"] != OPEN:
        return ("Check that the gateway runs at %s and that the NetworkPolicy allows it. "
                "The run did not start, because the gateway did not answer for 2 minutes." % where)
    return None


def main():
    try:
        address, port = gateway()
    except Exception:
        return "Report this defect in Hive: the start data has no gateway with an address and a URL."
    where = ("[%s]:%d" if ":" in address else "%s:%d") % (address, port)
    targets = tries(address, port)
    end = time.monotonic() + TEST_SECONDS
    with ThreadPoolExecutor(len(targets)) as pool:
        while True:
            results = dict(zip(targets, pool.map(attempt, targets.values())))
            line = decide(results, where)
            if line is None or time.monotonic() >= end:
                return line
            time.sleep(1)


if __name__ == "__main__":
    failure = main()
    if failure:
        print(failure, flush=True)
        sys.exit(1)
