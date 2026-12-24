# The notebook runtime's one route (internal/nbruntime): on the runtime's
# --internal network as host.docker.internal, relaying each of its ports
# to one of the instance's served APIs on the host. It dials nothing else.
#
#   relay.py BIGQUERY [DATAPROC]      8080 to BigQuery's REST port, and
#                                     8081 to the Dataproc API's (#2156);
#   relay.py PORT=HOST:PORT ...       PORT to HOST:PORT, for a Workbench
#                                     instance (#2198): BigQuery, Cloud
#                                     Storage, the Dataproc API and the
#                                     instance's metadata server;
#   relay.py PORT=proxy:HOST:PORT     the same, each connection begun with a
#                                     PROXY protocol version 2 header (as
#                                     internal/vmrelay's): the client's
#                                     address and the token in
#                                     CB_RELAY_TOKEN, so the instance's
#                                     metadata server answers only its own
#                                     notebook through its own relay (#3398);
#   relay.py in PORT=IP:PORT          inbound: PORT, published on the host's
#                                     loopback alone, to the instance's
#                                     JupyterLab on the internal network,
#                                     the console's proxy its one client.
import asyncio
import ipaddress
import os
import socket
import struct
import sys

# The relay's token (#3398), read once and taken out of the environment.
TOKEN = os.environ.pop("CB_RELAY_TOKEN", "").encode()


def resolve(hostport):
    host, port = hostport.rsplit(":", 1)
    return socket.gethostbyname(host), int(port)


# Resolved before the relay joins the internal network. A target is
# (address, port, proxied).
TARGETS = {}
args = sys.argv[1:]
inbound = bool(args) and args[0] == "in"
if inbound:
    args = args[1:]
if args and "=" not in args[0]:
    TARGETS[8080] = resolve(args[0]) + (False,)
    if len(args) > 1 and args[1]:
        TARGETS[8081] = resolve(args[1]) + (False,)
else:
    for a in args:
        port, target = a.split("=", 1)
        proxied = target.startswith("proxy:")
        if proxied:
            target = target[len("proxy:"):]
            if not TOKEN:
                sys.exit("relay.py: %s is proxied and CB_RELAY_TOKEN is not set" % port)
        if target:
            TARGETS[int(port)] = resolve(target) + (proxied,)


# PROXY protocol version 2 (internal/vmrelay.Encode): the PROXY command,
# TCP over IPv4, the client's address and port and the one it dialled, and
# the token in a TLV of type 0xE0.
SIGNATURE = b"\r\n\r\n\x00\r\nQUIT\n"


def proxy_header(writer):
    src, dst = writer.get_extra_info("peername"), writer.get_extra_info("sockname")
    try:
        sa, da = ipaddress.ip_address(src[0]), ipaddress.ip_address(dst[0])
    except (TypeError, ValueError, IndexError):
        return None
    if isinstance(sa, ipaddress.IPv6Address) and sa.ipv4_mapped:
        sa = sa.ipv4_mapped
    if isinstance(da, ipaddress.IPv6Address) and da.ipv4_mapped:
        da = da.ipv4_mapped
    if sa.version != 4 or da.version != 4:
        return None
    body = sa.packed + da.packed + struct.pack("!HH", src[1], dst[1]) + struct.pack("!BH", 0xE0, len(TOKEN)) + TOKEN
    return SIGNATURE + struct.pack("!BBH", 0x21, 0x11, len(body)) + body


async def pipe(reader, writer):
    try:
        while True:
            data = await reader.read(65536)
            if not data:
                break
            writer.write(data)
            await writer.drain()
    except Exception:
        pass
    finally:
        try:
            writer.close()
        except Exception:
            pass


def handler(target):
    host, port, proxied = target

    async def handle(reader, writer):
        header = b""
        if proxied:
            header = proxy_header(writer)
            if header is None:
                writer.close()
                return
        try:
            up_reader, up_writer = await asyncio.open_connection(host, port)
        except Exception:
            writer.close()
            return
        if header:
            up_writer.write(header)
        await asyncio.gather(pipe(reader, up_writer), pipe(up_reader, writer))
    return handle


async def main():
    servers = [await asyncio.start_server(handler(t), "0.0.0.0", port) for port, t in TARGETS.items()]
    print("ready", flush=True)
    await asyncio.gather(*(s.serve_forever() for s in servers))


asyncio.run(main())
