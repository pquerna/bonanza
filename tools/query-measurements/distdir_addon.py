# mitmproxy addon: answer github.com archive downloads from the local distdir
# (hash-verified copies rebuilt from git); everything else goes upstream untouched.
import os
from mitmproxy import http

DISTDIR = "/tmp/distdir"

def request(flow: http.HTTPFlow) -> None:
    if flow.request.pretty_host != "github.com" or "/archive/" not in flow.request.path:
        return
    name = os.path.basename(flow.request.path.split("?")[0])
    p = os.path.join(DISTDIR, name)
    if os.path.isfile(p):
        with open(p, "rb") as f:
            flow.response = http.Response.make(200, f.read(), {"Content-Type": "application/octet-stream"})
