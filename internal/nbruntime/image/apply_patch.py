"""Applies a unified diff (diff -ruN a/ b/) to a directory, strictly.

The notebook runtime's image has no patch(1); this applies
plugins-aiohttp.patch to site-packages at build (#2490). Every hunk must
match its context and removed lines exactly at its stated line; anything
else fails the build, so a changed upstream file never half-applies.

Usage: python3 -I apply_patch.py PATCH ROOT
"""

import re
import sys

HUNK = re.compile(r"^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@")


def parse(text):
    files, cur, hunk = [], None, None
    for line in text.splitlines():
        if line.startswith("--- "):
            cur = None
        elif line.startswith("+++ "):
            path = line[4:].split("\t")[0]
            if not path.startswith("b/"):
                sys.exit("apply_patch: unexpected path " + path)
            cur = (path[2:], [])
            files.append(cur)
        elif line.startswith("@@"):
            m = HUNK.match(line)
            if not m or cur is None:
                sys.exit("apply_patch: bad hunk header " + line)
            hunk = (int(m.group(1)), [])
            cur[1].append(hunk)
        elif hunk is not None and cur is not None and line[:1] in (" ", "-", "+"):
            hunk[1].append(line)
        elif hunk is not None and line == "":
            hunk[1].append(" ")
    return files


def main():
    patch, root = sys.argv[1], sys.argv[2]
    for path, hunks in parse(open(patch, encoding="utf-8").read()):
        full = root.rstrip("/") + "/" + path
        with open(full, encoding="utf-8") as f:
            lines = f.read().split("\n")
        offset = 0
        for start, body in hunks:
            old = [l[1:] for l in body if l[0] in " -"]
            new = [l[1:] for l in body if l[0] in " +"]
            at = start - 1 + offset
            if lines[at:at + len(old)] != old:
                sys.exit("apply_patch: %s: hunk at line %d does not match" % (path, start))
            lines[at:at + len(old)] = new
            offset += len(new) - len(old)
        with open(full, "w", encoding="utf-8") as f:
            f.write("\n".join(lines))
        print("apply_patch: patched " + path)


if __name__ == "__main__":
    main()
