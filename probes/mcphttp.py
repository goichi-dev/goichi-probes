import base64, hashlib, hmac, http.client, json, os, re, socket, subprocess, sys, time

BIN = os.environ["PROBE_BIN"]
EXE = os.environ.get("PROBE_EXE", "")
WORK = os.path.join(os.environ["PROBE_WORK"], "mcphttp")
os.makedirs(WORK, exist_ok=True)
SECRET = "0123456789abcdef0123456789abcdef"
results = []


def check(name, ok, detail=""):
    results.append(bool(ok))
    print(("PASS " if ok else "FAIL ") + name + ("" if ok else "  -> " + str(detail)[:300]))


def jwt(secret, ttl):
    enc = lambda b: base64.urlsafe_b64encode(b).rstrip(b"=")
    h = enc(json.dumps({"alg": "HS256", "typ": "JWT"}).encode())
    p = enc(json.dumps({"sub": "alice", "exp": int(time.time()) + ttl}).encode())
    return (h + b"." + p + b"." + enc(hmac.new(secret.encode(), h + b"." + p, hashlib.sha256).digest())).decode()


GOOD, BAD, OLD = jwt(SECRET, 600), jwt("wrongwrongwrongwrongwrongwrong12", 600), jwt(SECRET, -60)
NONE = "eyJhbGciOiJub25lIn0.eyJzdWIiOiJhbGljZSIsImV4cCI6OTk5OTk5OTk5OX0."
PING = b'{"jsonrpc":"2.0","id":1,"method":"ping"}'
JSON = {"Content-Type": "application/json"}


def req(port, method="POST", body=PING, headers=None, path="/mcp"):
    c = http.client.HTTPConnection("127.0.0.1", port, timeout=10)
    h = dict(headers if headers is not None else JSON)
    data = body if method == "POST" else b""
    c.putrequest(method, path, skip_host="Host" in h, skip_accept_encoding=True)
    for k, v in h.items():
        c.putheader(k, v)
    if method == "POST":
        c.putheader("Content-Length", str(len(data)))
    c.endheaders(data or None)
    r = c.getresponse()
    data = r.read()
    c.close()
    return r.status, data


def expect(name, want, port, **kw):
    try:
        got, body = req(port, **kw)
    except Exception as e:
        got, body = None, repr(e)
    check(name, got == want, (got, body[:120] if isinstance(body, bytes) else body))


def sdk(url, token=""):
    args = [os.path.join(BIN, "mcpclient" + EXE), url] + ([token] if token else [])
    return subprocess.run(args, capture_output=True, text=True, encoding="utf-8", timeout=60).stdout


def start(mode):
    log = open(os.path.join(WORK, mode + ".log"), "wb")
    p = subprocess.Popen([os.path.join(BIN, "mcpserver" + EXE), mode], cwd=WORK, stdout=log, stderr=subprocess.STDOUT)
    time.sleep(2)
    return p, log


def stop(p, log):
    p.kill()
    p.wait()
    log.close()


p, log = start("std")
try:
    P = 3501
    expect("origin evil -> 403", 403, P, headers=dict(JSON, Origin="http://evil.example"))
    expect("origin rebinding -> 403", 403, P, headers=dict(JSON, Origin="http://attacker.test:3501", Host="attacker.test:3501"))
    expect("origin null -> 403", 403, P, headers=dict(JSON, Origin="null"))
    expect("origin localhost -> 200", 200, P, headers=dict(JSON, Origin="http://localhost:6274"))
    expect("text/plain (cross-site form) -> 415", 415, P, headers={"Content-Type": "text/plain"})
    expect("GET -> 405", 405, P, method="GET", headers={})
    expect("DELETE -> 405", 405, P, method="DELETE", headers={})
    expect("batch -> 400", 400, P, body=b"[" + PING + b"]")
    expect("parse error -> 400", 400, P, body=b"{bad")
    expect("unsupported version header -> 400", 400, P, headers=dict(JSON, **{"MCP-Protocol-Version": "1999-01-01"}))
    expect("no auth, via proxy -> 403", 403, P, headers=dict(JSON, **{"X-Forwarded-For": "203.0.113.9"}))
    expect("notification -> 202", 202, P, body=b'{"jsonrpc":"2.0","method":"notifications/initialized"}')
    expect("Accept text/html only -> 406", 406, P, headers=dict(JSON, Accept="text/html"))
    expect("other path -> 404", 404, P, path="/other")
    s = socket.create_connection(("127.0.0.1", P), timeout=10)
    s.sendall(b"POST /mcp HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Type: application/json\r\nContent-Length: 2000000\r\n\r\n{")
    head = s.recv(4096)
    s.close()
    m = re.match(rb"HTTP/1\.1 (\d{3})", head)
    check("2MB body -> 413 before it is read", m and m.group(1) == b"413", head[:120])
    for d in (20000, 500000):
        nest = b'{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"message":' + b"[" * d + b"]" * d + b"}}}"
        expect("json nesting %d -> 400" % d, 400, P, body=nest)
    expect("still alive -> 200", 200, P)
    out = sdk("http://127.0.0.1:3501/mcp")
    for name, want in [("sdk echo", 'call echo isError=false text="สวัสดี"'),
                       ("sdk panic detail hidden", 'call panic isError=true text="internal error"'),
                       ("sdk tool timeout", 'call slow isError=true text="timed out"'),
                       ("sdk resource read", 'resource: {"v":1}'),
                       ("sdk prompt required argument", "missing required argument: text")]:
        check(name, want in out, out[-300:])
finally:
    stop(p, log)

for mode, port in (("auth", 3501), ("muxauth", 3500)):
    p, log = start(mode)
    try:
        auth = lambda t: dict(JSON, Authorization="Bearer " + t)
        expect(mode + " no token -> 401", 401, port)
        expect(mode + " bad signature -> 401", 401, port, headers=auth(BAD))
        expect(mode + " expired -> 401", 401, port, headers=auth(OLD))
        expect(mode + " alg none -> 401", 401, port, headers=auth(NONE))
        expect(mode + " good token -> 200", 200, port, headers=auth(GOOD))
        expect(mode + " good token, evil origin -> 403", 403, port, headers=dict(auth(GOOD), Origin="https://evil.example"))
        out = sdk("http://127.0.0.1:%d/mcp" % port, GOOD)
        check(mode + " claims reach the tool", "sub:alice" in out, out[-300:])
    finally:
        stop(p, log)

print("TOTAL %d/%d PASS" % (sum(results), len(results)))
sys.exit(0 if all(results) else 1)
