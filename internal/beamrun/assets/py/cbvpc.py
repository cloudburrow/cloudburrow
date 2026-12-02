# A Dataflow job's workers' way onto their VPC network (internal/beamrun,
# #2266): Dataflow's workers are VMs on the job's network, so a worker
# reaches the network's VMs at their internal IPs, on any port, by their
# internal DNS names, under the network's firewall rules. Here the
# workers are containers on an --internal Docker network; this runs, with
# CAP_NET_ADMIN and /dev/net/tun, in the network namespace they share
# (the job server's, or the Flex Template launcher's holder), and:
#   - makes a tunnel device, cbvpc0, holding TUNNEL_IP, and routes each
#     range of the network through it (the "route CIDR" lines of CONF,
#     read every 2 seconds, so a subnetwork added later is routed too);
#   - carries each packet the device gives it over one TCP connection to
#     RELAY:PORT (the job's relay, which sends it on to CloudBurrow and from
#     there to the job's gateway on the network, a pod of the network's
#     VXLAN segment: cmd/cloudburrow/dataflowvpc.go), as a 2-byte
#     big-endian length and the packet, and writes each packet that comes
#     back the same way to the device; while the connection is down,
#     packets are dropped, as a network without a route drops them, and it
#     is dialled again every second;
#   - keeps the network's internal DNS names ("host IP NAME..." lines of
#     CONF) in a block of /etc/hosts, the hosts file the namespace's
#     containers share.
# So a worker's TCP handshake is the VM's own: refused when nothing
# listens, unanswered when a firewall rule drops it.
#
#   cbvpc.py RELAY PORT TUNNEL_IP MTU CONF
#
# It speaks ioctl and rtnetlink itself: the SDK images it runs in have no
# iproute2.
import fcntl
import os
import select
import socket
import struct
import sys
import time

NAME = b"cbvpc0"
TUNSETIFF = 0x400454CA
IFF_TUN, IFF_NO_PI = 0x0001, 0x1000
SIOCSIFADDR, SIOCSIFNETMASK, SIOCGIFFLAGS, SIOCSIFFLAGS, SIOCSIFMTU = 0x8916, 0x891C, 0x8913, 0x8914, 0x8922
IFF_UP, IFF_RUNNING = 0x1, 0x40
RTM_NEWROUTE, RTM_DELROUTE = 24, 25
NLMSG_ERROR = 2
NLM_F_REQUEST, NLM_F_ACK, NLM_F_REPLACE, NLM_F_CREATE = 0x1, 0x4, 0x100, 0x400
RTA_DST, RTA_OIF, RTA_PREFSRC = 1, 4, 7
RT_TABLE_MAIN, RTPROT_STATIC, RT_SCOPE_LINK, RTN_UNICAST = 254, 4, 253, 1
EEXIST, ESRCH = 17, 3
HOSTS = "/etc/hosts"
BEGIN, END = "# cloudburrow-vpc begin", "# cloudburrow-vpc end"


def ifreq_addr(ip):
    return struct.pack("16sH2s4s8s", NAME, socket.AF_INET, b"\0\0", socket.inet_aton(ip), b"\0" * 8)


def make_tun(ip, mtu):
    tun = os.open("/dev/net/tun", os.O_RDWR)
    fcntl.ioctl(tun, TUNSETIFF, struct.pack("16sH22x", NAME, IFF_TUN | IFF_NO_PI))
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    fcntl.ioctl(s, SIOCSIFADDR, ifreq_addr(ip))
    fcntl.ioctl(s, SIOCSIFNETMASK, ifreq_addr("255.255.255.255"))
    fcntl.ioctl(s, SIOCSIFMTU, struct.pack("16si20x", NAME, mtu))
    flags = struct.unpack("16sH", fcntl.ioctl(s, SIOCGIFFLAGS, struct.pack("16sH22x", NAME, 0))[:18])[1]
    fcntl.ioctl(s, SIOCSIFFLAGS, struct.pack("16sH22x", NAME, flags | IFF_UP | IFF_RUNNING))
    s.close()
    return tun


def rta(kind, data):
    length = 4 + len(data)
    return struct.pack("=HH", length, kind) + data + b"\0" * ((4 - length % 4) % 4)


class Routes:
    def __init__(self, index, src):
        self.sock = socket.socket(socket.AF_NETLINK, socket.SOCK_RAW, 0)  # NETLINK_ROUTE
        self.sock.bind((0, 0))
        self.index, self.src, self.seq, self.have = index, socket.inet_aton(src), 0, set()

    def call(self, kind, cidr):
        net, bits = cidr.split("/")
        self.seq += 1
        body = struct.pack("=BBBBBBBBI", socket.AF_INET, int(bits), 0, 0, RT_TABLE_MAIN, RTPROT_STATIC, RT_SCOPE_LINK, RTN_UNICAST, 0)
        body += rta(RTA_DST, socket.inet_aton(net)) + rta(RTA_OIF, struct.pack("=I", self.index))
        flags = NLM_F_REQUEST | NLM_F_ACK
        if kind == RTM_NEWROUTE:
            body += rta(RTA_PREFSRC, self.src)
            flags |= NLM_F_CREATE | NLM_F_REPLACE
        self.sock.send(struct.pack("=IHHII", 16 + len(body), kind, flags, self.seq, 0) + body)
        while True:
            msg = self.sock.recv(65536)
            _, mtype, _, got, _ = struct.unpack("=IHHII", msg[:16])
            if got != self.seq:
                continue
            if mtype == NLMSG_ERROR:
                err = -struct.unpack("=i", msg[16:20])[0]
                if err not in (0, EEXIST, ESRCH):
                    raise OSError(err, "route %s" % cidr)
            return

    def set(self, want):
        for c in sorted(want - self.have):
            self.call(RTM_NEWROUTE, c)
        for c in sorted(self.have - want):
            self.call(RTM_DELROUTE, c)
        self.have = set(want)


def set_hosts(lines):
    """Puts lines in this namespace's hosts file, between BEGIN and END,
    in place (the file is a bind mount the containers share)."""
    try:
        with open(HOSTS) as f:
            cur = f.read()
    except OSError:
        return
    kept, inside = [], False
    for line in cur.splitlines():
        if line == BEGIN:
            inside = True
        elif line == END:
            inside = False
        elif not inside:
            kept.append(line)
    new = "\n".join(kept) + "\n"
    if lines:
        new += BEGIN + "\n" + "\n".join(lines) + "\n" + END + "\n"
    if new != cur:
        with open(HOSTS, "r+") as f:
            f.seek(0)
            f.write(new)
            f.truncate()


def read_conf(path):
    routes, hosts = set(), []
    try:
        with open(path) as f:
            for line in f:
                kind, _, rest = line.strip().partition(" ")
                if kind == "route" and "/" in rest:
                    routes.add(rest)
                elif kind == "host" and rest:
                    hosts.append(rest)
    except OSError:
        return None
    return routes, hosts


def main():
    relay, port, ip, mtu, conf = sys.argv[1], int(sys.argv[2]), sys.argv[3], int(sys.argv[4]), sys.argv[5]
    tun = make_tun(ip, mtu)
    routes = Routes(socket.if_nametoindex(NAME.decode()), ip)

    def apply():
        c = read_conf(conf)
        if c is not None:
            routes.set(c[0])
            set_hosts(c[1])

    apply()
    print("ready", flush=True)
    sock, buf, next_conf, next_dial = None, b"", time.monotonic() + 2, 0.0
    while True:
        now = time.monotonic()
        if now >= next_conf:
            apply()
            next_conf = now + 2
        if sock is None and now >= next_dial:
            try:
                sock = socket.create_connection((relay, port), timeout=5)
                sock.settimeout(None)
                sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
                buf = b""
            except OSError:
                sock, next_dial = None, now + 1
        ready, _, _ = select.select([tun] + ([sock] if sock else []), [], [], 1.0)
        if tun in ready:
            pkt = os.read(tun, 65535)
            if sock is not None:
                try:
                    sock.sendall(struct.pack("!H", len(pkt)) + pkt)
                except OSError:
                    sock.close()
                    sock, next_dial = None, now + 1
        if sock is not None and sock in ready:
            try:
                data = sock.recv(65536)
            except OSError:
                data = b""
            if not data:
                sock.close()
                sock, next_dial = None, now + 1
                continue
            buf += data
            while len(buf) >= 2:
                n = struct.unpack("!H", buf[:2])[0]
                if len(buf) < 2 + n:
                    break
                try:
                    os.write(tun, buf[2:2 + n])
                except OSError:
                    pass
                buf = buf[2 + n:]


main()
