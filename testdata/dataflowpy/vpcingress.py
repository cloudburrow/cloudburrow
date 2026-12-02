# A batch pipeline whose one step has the worker take connections from a
# VM of its VPC network (#2266, TestPythonDataflowWorkersTakeConnections):
# Dataflow's workers are VMs on the job's network that "send and receive
# network traffic on TCP port 12345 for streaming jobs" and "12346 for
# batch jobs" where an ingress rule allows it (dataflow/docs/guides/
# routes-firewall). The step listens on TCP 12345 and 12346, answering
# each connection with "worker-PORT"; then it connects to the VM's caller
# (--vm, port 7000) and asks it to call back on 12345, 12346 and 12347;
# the caller dials the address the worker's connection came from on each
# port and answers what it got, which the step writes to --output.
import argparse
import logging
import socket
import sys
import threading

import apache_beam as beam
from apache_beam.options.pipeline_options import PipelineOptions

PORTS = (12345, 12346)
ASK = (12345, 12346, 12347)


def serve(port):
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", port))
    s.listen(8)
    while True:
        c, _ = s.accept()
        try:
            c.sendall(b"worker-%d\n" % port)
        finally:
            c.close()


class CallMeBack(beam.DoFn):
    def __init__(self, vm):
        self.vm = vm

    def setup(self):
        for p in PORTS:
            threading.Thread(target=serve, args=(p,), daemon=True).start()

    def process(self, _):
        c = socket.create_connection((self.vm, 7000), timeout=120)
        try:
            c.sendall(("ports %s\n" % " ".join(str(p) for p in ASK)).encode())
            got = c.makefile().readline().strip()
        finally:
            c.close()
        logging.info("the caller answered: %s", got)
        yield got


def main(argv):
    ap = argparse.ArgumentParser()
    ap.add_argument("--vm", required=True)
    ap.add_argument("--output", required=True)
    known, rest = ap.parse_known_args(argv)
    p = beam.Pipeline(options=PipelineOptions(rest))
    _ = (p | "Create" >> beam.Create(["call"]) | "CallMeBack" >> beam.ParDo(CallMeBack(known.vm))
         | "Write" >> beam.io.WriteToText(known.output, shard_name_template=""))
    result = p.run()
    result.wait_until_finish()
    print("STATE %s" % result.state)


if __name__ == "__main__":
    logging.getLogger().setLevel(logging.INFO)
    main(sys.argv[1:])
