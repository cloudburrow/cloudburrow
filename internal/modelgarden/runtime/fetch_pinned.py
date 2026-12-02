# CloudBurrow Model Garden serving runtime (#2295), Apache-2.0.
#
# Downloads a model whose licence the end user accepted (BigQuery's
# TimesFM 3.0 and TabFM, internal/modelgarden's gatedmodels.go) from the
# Hugging Face Hub at its pinned revision, file by file, and checks each
# against its pinned size and hash before anything loads it. Python's
# standard library only, so it runs before the runtime's packages are
# installed.
#
#   MODEL_ID       the repository, such as google/timesfm-3.0-pytorch
#   HF_REVISION    its pinned commit
#   MODEL_PINS     one file a line: "path size sha256:HEX" (the LFS
#                  object's SHA-256) or "path size gitsha1:HEX" (the git
#                  blob's SHA-1, for a small file)
#   HF_ENDPOINT    the hub (https://huggingface.co when unset); the compat
#                  tests' fixture names its own fake hub here
#   TERMS_*        the acceptance the download goes ahead on: without
#                  TERMS_ACCEPTED_BY and TERMS_ACCEPTED_AT nothing is
#                  downloaded
#
# A file already in place that matches its pin is kept; one that does not,
# or a download that does not, is deleted and the script exits 1, saying
# which file and which hashes. Anonymous: no token is sent.
import hashlib
import os
import sys
import urllib.parse
import urllib.request

CHUNK = 8 << 20


def parse_pins(text):
    pins = []
    for line in text.splitlines():
        line = line.strip()
        if not line:
            continue
        parts = line.split(" ")
        if len(parts) != 3 or ":" not in parts[2]:
            raise SystemExit(f"cloudburrow: bad MODEL_PINS line {line!r}")
        path, size, h = parts
        algo, digest = h.split(":", 1)
        if algo not in ("sha256", "gitsha1") or ".." in path.split("/") or path.startswith("/"):
            raise SystemExit(f"cloudburrow: bad MODEL_PINS line {line!r}")
        pins.append((path, int(size), algo, digest.lower()))
    if not pins:
        raise SystemExit("cloudburrow: MODEL_PINS names no file")
    return pins


def digest_of(path, size, algo):
    h = hashlib.sha256() if algo == "sha256" else hashlib.sha1()
    if algo == "gitsha1":
        h.update(f"blob {size}\0".encode())
    with open(path, "rb") as f:
        while True:
            b = f.read(CHUNK)
            if not b:
                break
            h.update(b)
    return h.hexdigest()


def matches(path, size, algo, digest):
    return os.path.isfile(path) and os.path.getsize(path) == size and digest_of(path, size, algo) == digest


def main() -> int:
    target = sys.argv[1]
    repo, rev = os.environ["MODEL_ID"], os.environ["HF_REVISION"]
    by, at = os.environ.get("TERMS_ACCEPTED_BY", ""), os.environ.get("TERMS_ACCEPTED_AT", "")
    licence = os.environ.get("TERMS_LICENCE", "its licence")
    if not by or not at:
        print(f"cloudburrow: {repo} is published under the {licence}, which nobody accepted: nothing is downloaded", flush=True)
        return 1
    if len(rev) != 40 or any(c not in "0123456789abcdef" for c in rev):
        print(f"cloudburrow: HF_REVISION {rev!r} is not a pinned commit", flush=True)
        return 1
    hub = os.environ.get("HF_ENDPOINT", "https://huggingface.co").rstrip("/")
    pins = parse_pins(os.environ["MODEL_PINS"])
    print(f"cloudburrow: {licence} ({os.environ.get('TERMS_LICENCE_URL', '')}) accepted by {by} at {at} via "
          f"{os.environ.get('TERMS_VIA', '')}; downloading {repo} at {rev} from {hub}", flush=True)
    for path, size, algo, digest in pins:
        dest = os.path.join(target, path)
        if matches(dest, size, algo, digest):
            print(f"cloudburrow: {path} is in place and matches its pinned {algo}", flush=True)
            continue
        os.makedirs(os.path.dirname(dest) or ".", exist_ok=True)
        url = f"{hub}/{repo}/resolve/{rev}/{urllib.parse.quote(path)}"
        part = dest + ".part"
        print(f"cloudburrow: downloading {path} ({size} bytes)", flush=True)
        req = urllib.request.Request(url, headers={"User-Agent": "cloudburrow-fetch-pinned"})
        try:
            with urllib.request.urlopen(req, timeout=60) as resp, open(part, "wb") as out:
                while True:
                    b = resp.read(CHUNK)
                    if not b:
                        break
                    out.write(b)
        except Exception as e:  # the hub's or the network's failure
            if os.path.exists(part):
                os.remove(part)
            print(f"cloudburrow: downloading {path} from {url} failed: {e}", flush=True)
            return 1
        got_size = os.path.getsize(part)
        got = digest_of(part, got_size, algo)
        if got_size != size or got != digest:
            os.remove(part)
            print(f"cloudburrow: {path} failed its pin: {got_size} bytes, {algo} {got}; pinned {size} bytes, "
                  f"{algo} {digest}. It was deleted and nothing is served.", flush=True)
            return 1
        os.replace(part, dest)
    print("cloudburrow: download complete, every file matches its pin", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
