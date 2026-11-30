#!/usr/bin/env python3
"""One MCP tool call over stdio: an agent's request, as an MCP host sends it.

  mcpcall.py TOOL JSON-ARGS -- command args...   (e.g. -- cerberus mcp)
  mcpcall.py --list -- command args...

Prints the tools/call result (or the tool names) as JSON; exit 1 when the result is an error.
"""
import json
import subprocess
import sys

args = sys.argv[1:]
sep = args.index("--")
head, cmd = args[:sep], args[sep + 1:]
listing = head[:1] == ["--list"]
p = subprocess.Popen(cmd, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)


def send(m):
    p.stdin.write(json.dumps(m) + "\n")
    p.stdin.flush()


def wait(i):
    for line in p.stdout:
        line = line.strip()
        if not line:
            continue
        try:
            m = json.loads(line)
        except ValueError:
            continue
        if m.get("id") == i:
            return m
    return None


send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18", "capabilities": {},
                                                                    "clientInfo": {"name": "rehearsal-agent", "version": "0"}}})
wait(1)
send({"jsonrpc": "2.0", "method": "notifications/initialized"})
if listing:
    send({"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
    r = wait(2)
    print(json.dumps(sorted(t["name"] for t in (r or {}).get("result", {}).get("tools", []))))
    code = 0 if r and "result" in r else 1
else:
    send({"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": head[0], "arguments": json.loads(head[1])}})
    r = wait(2)
    print(json.dumps(r))
    code = 1 if (not r or "error" in r or r.get("result", {}).get("isError")) else 0
p.stdin.close()
try:
    p.wait(timeout=10)
except subprocess.TimeoutExpired:
    p.kill()
sys.exit(code)
