"""Fixed peer helper. Read one request on stdin. Only public facts leave the peer."""
import fcntl
import json
import os
from pathlib import Path
import pwd
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import time

BEGIN = b"# BEGIN fleet-ssh"
END = b"# END fleet-ssh"


def unrelated(data, blobs):
    kept = []
    position = None
    inside = False
    for raw in data.splitlines(keepends=True):
        line = raw.rstrip(b"\r\n")
        if line == BEGIN or re.fullmatch(rb"# BEGIN fleet-ssh \(managed: [^()]+\)", line):
            if inside:
                raise ValueError("nested block")
            if position is None:
                position = len(kept)
            inside = True
        elif line == END:
            if not inside:
                raise ValueError("unexpected end")
            inside = False
        elif not inside and not granted(line, blobs):
            kept.append(raw)
    if inside:
        raise ValueError("missing end")
    return kept, position


def granted(line, blobs):
    if not blobs or not line.strip() or line.lstrip().startswith(b"#"):
        return False
    # Read only options, type and key. A comment may itself contain a key.
    words = shlex.shlex(line.decode(errors="surrogateescape"), posix=True)
    words.whitespace_split = True
    words.commenters = ""
    try:
        first = next(words)
        if first != "ssh-ed25519" and next(words) != "ssh-ed25519":
            return False
        return next(words) in blobs
    except (StopIteration, ValueError):
        return False


def manage(root, req):
    changes = {}
    created = []
    for name, lines in req["blocks"].items():
        path = root / name
        if path.is_symlink() and not path.exists():
            raise ValueError("broken link")
        path = path.resolve()
        old = path.read_bytes() if path.exists() else b""
        kept, position = unrelated(old, req["blobs"] if name == "authorized_keys" else [])
        block = BEGIN + b"\n" + "\n".join(lines).encode() + b"\n" + END + b"\n"
        # Keep lines appended since the last sync in place. Config must
        # precede wildcard defaults because OpenSSH takes the first value.
        if name == "config":
            position = 0
        elif position is None:
            position = len(kept) if not kept or kept[-1].endswith(b"\n") else 0
        kept.insert(position, block)
        new = b"".join(kept)
        if new != old:
            changes[name] = (path, new)

    if req["action"] == "sync":
        # Complete every backup on this machine before the first replacement.
        for name, (path, _) in changes.items():
            if path.exists():
                suffix = ".before-fleet-ssh-" + req["stamp"]
                backup = root / (name + suffix)
                with backup.open("xb") as out:
                    with path.open("rb") as src:
                        shutil.copyfileobj(src, out)
                    out.flush()
                    os.fsync(out.fileno())
                shutil.copystat(path, backup)
                if backup.read_bytes() != path.read_bytes():
                    raise IOError("backup mismatch")
            else:
                created.append(name)
        for path, new in changes.values():
            with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
                try:
                    out.write(new)
                    out.flush()
                    os.fsync(out.fileno())
                    os.replace(out.name, path)
                finally:
                    if os.path.exists(out.name):
                        os.unlink(out.name)
    return {"files": list(changes), "created": created}


def check(req):
    failures = []
    for name in req["targets"]:
        for attempt in range(2):
            try:
                result = subprocess.run(
                    ["ssh", "-oBatchMode=yes", "-oConnectTimeout=8",
                     "-oStrictHostKeyChecking=yes", "-oUpdateHostKeys=no",
                     "-oControlPath=none", name, "whoami && ls / >/dev/null && echo ls-ok"],
                    stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                    stderr=subprocess.DEVNULL, timeout=15)
                if result.returncode == 0 and result.stdout == (req["user"] + "\nls-ok\n").encode():
                    break
            except subprocess.TimeoutExpired:
                pass
            if not attempt:
                time.sleep(0.5)
        else:
            failures.append(name)
    return {"failures": failures}


def identities(root, names, bootstrap):
    # Only bootstrap the default on a pristine machine. Never replace a key,
    # guess among existing keys, or generate an extra identity.
    if bootstrap and names == ["id_ed25519"] and all(
            p.name in {"authorized_keys", "config", "known_hosts"} for p in root.iterdir()):
        subprocess.run(["ssh-keygen", "-q", "-t", "ed25519", "-N", "",
                        "-C", "fleet-ssh", "-f", str(root / names[0])],
                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, check=True)
    return [(root / (name + ".pub")).read_text() for name in names]


def run(req):
    account = pwd.getpwuid(os.getuid())
    if account.pw_name != req["user"]:
        raise ValueError("wrong user")
    root = Path(account.pw_dir) / ".ssh"
    if req["action"] == "check":
        return check(req)
    if req.get("bootstrap"):
        root.mkdir(mode=0o700, exist_ok=True)
    os.umask(0o077)
    fd = os.open(root, os.O_RDONLY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        if req["action"] == "facts":
            host = Path("/etc/ssh/ssh_host_ed25519_key.pub")
            return {"host": host.read_text(),
                    "keys": identities(root, req["identities"], req.get("bootstrap"))}
        return manage(root, req)
    finally:
        os.close(fd)


if __name__ == "__main__":
    print(json.dumps(run(json.load(sys.stdin))))
