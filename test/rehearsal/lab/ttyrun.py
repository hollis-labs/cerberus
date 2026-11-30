#!/usr/bin/env python3
"""Run a command on a pseudo-terminal and answer the old build's typed confirmations.

The old CLI decides approvals, applies policy and installs plugins only from an interactive
terminal, after a typed confirmation that names what is being confirmed. This plays the person at
the terminal: it reads the prompt and types back exactly what the prompt asks for.

  ttyrun.py [--answer TEXT] -- command args...

Without --answer it types the phrase in the prompt: `Type "apply 1a2b" to apply`, or the target
in `Type the target (atlas-api) to approve`, or the plugin id. Exit status is the command's.
"""
import os
import pty
import re
import select
import sys

PROMPTS = [
    re.compile(rb'Type "([^"]+)" to [a-z]+'),
    re.compile(rb'Type the [a-z -]+ \(([^)]+)\)'),
    re.compile(rb"[Tt]ype (?:the plugin id )?[\"']?([A-Za-z0-9._-]+)[\"']? to (?:install|accept|confirm)"),
]


def main():
    args = sys.argv[1:]
    answer = None
    if args[:1] == ["--answer"]:
        answer = args[1].encode()
        args = args[2:]
    if args[:1] == ["--"]:
        args = args[1:]
    pid, fd = pty.fork()
    if pid == 0:
        os.execvp(args[0], args)
    buf = b""
    answered = False
    while True:
        try:
            r, _, _ = select.select([fd], [], [], 120)
        except InterruptedError:
            continue
        if not r:
            os.kill(pid, 9)
            break
        try:
            data = os.read(fd, 4096)
        except OSError:
            break
        if not data:
            break
        sys.stdout.buffer.write(data)
        sys.stdout.buffer.flush()
        buf += data
        if answered:
            continue
        tail = buf.rstrip()
        if not tail.endswith(b":"):
            continue
        last = tail.splitlines()[-1] if tail else b""
        if answer is None and b"ype" not in last:
            continue
        reply = answer
        if reply is None:
            for p in PROMPTS:
                m = p.search(last)
                if m:
                    reply = m.group(1)
                    break
        if reply is not None:
            os.write(fd, reply + b"\n")
            answered = True
    _, status = os.waitpid(pid, 0)
    sys.exit(os.waitstatus_to_exitcode(status))


if __name__ == "__main__":
    main()
