import base64, hashlib, hmac, json, os, re, secrets, socket, subprocess, sys, threading, time

BIN = os.environ["PROBE_BIN"]
EXE = os.environ.get("PROBE_EXE", "")
D = os.path.join(os.environ["PROBE_WORK"], "release")
os.makedirs(os.path.join(D, "public"), exist_ok=True)
open(os.path.join(D, "public", "f.txt"), "wb").write(b"asset-ok\n")
for decoy in (os.path.join(D, "go.mod"), os.path.join(os.path.dirname(D), "go.mod")):
    open(decoy, "w").write("module relcheck\n")
SECRET = secrets.token_hex(16)
received, lock, results = [], threading.Lock(), []

def check(name, ok, detail=""):
    results.append((name, bool(ok)))
    print(("PASS " if ok else "FAIL ") + name + ("" if ok else "  -> " + str(detail)[:300]))

def read_request(c):
    data = b""
    while b"\r\n\r\n" not in data:
        chunk = c.recv(65536)
        if not chunk:
            return data
        data += chunk
    head, _, rest = data.partition(b"\r\n\r\n")
    m = re.search(rb"(?im)^content-length:\s*(\d+)", head)
    if m:
        while len(rest) < int(m.group(1)):
            chunk = c.recv(65536)
            if not chunk:
                break
            rest += chunk
    return head + b"\r\n\r\n" + rest

def serve(c):
    c.settimeout(3)
    try:
        while True:
            req = read_request(c)
            if not req:
                break
            with lock:
                received.append(req)
            if re.search(rb"(?im)^upgrade:\s*websocket", req):
                key = re.search(rb"(?im)^sec-websocket-key:\s*(\S+)", req)
                acc = base64.b64encode(hashlib.sha1((key.group(1) if key else b"") + b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest())
                c.sendall(b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acc + b"\r\n\r\n")
                time.sleep(0.3)
                break
            c.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok")
    except Exception:
        pass
    finally:
        c.close()

def backend():
    s = socket.socket()
    s.bind(("127.0.0.1", 3190))
    s.listen(64)
    while True:
        c, _ = s.accept()
        threading.Thread(target=serve, args=(c,), daemon=True).start()

def rec(path):
    with lock:
        return [r for r in received if r.split(b"\r\n", 1)[0].split(b" ")[1].startswith(path.encode())]

def headers(r):
    out = []
    for line in r.split(b"\r\n\r\n", 1)[0].split(b"\r\n")[1:]:
        k, _, v = line.partition(b":")
        out.append((k.strip().lower().decode(), v.strip().decode()))
    return out

def hv(r, name):
    return [v for k, v in headers(r) if k == name]

def raw(port, data, wait=1.5):
    s = socket.create_connection(("127.0.0.1", port), timeout=3)
    s.sendall(data)
    s.settimeout(wait)
    out, closed = b"", False
    try:
        while True:
            chunk = s.recv(65536)
            if not chunk:
                closed = True
                break
            out += chunk
    except socket.timeout:
        pass
    s.close()
    return out, closed

def status(out):
    m = re.match(rb"HTTP/1\.1 (\d{3})", out)
    return int(m.group(1)) if m else None

def get(port, path, extra=b""):
    out, _ = raw(port, b"GET " + path.encode() + b" HTTP/1.1\r\nHost: x\r\n" + extra + b"Connection: close\r\n\r\n")
    return status(out), out.split(b"\r\n\r\n", 1)[-1]

def jwt():
    enc = lambda b: base64.urlsafe_b64encode(b).rstrip(b"=")
    h = enc(json.dumps({"alg": "HS256", "typ": "JWT"}).encode())
    p = enc(json.dumps({"sub": "t", "exp": int(time.time()) + 3600}).encode())
    return (h + b"." + p + b"." + enc(hmac.new(SECRET.encode(), h + b"." + p, hashlib.sha256).digest())).decode()

def mstr(b):
    return len(b).to_bytes(2, "big") + b

def connack(port, password=None):
    flags, payload = 0x02, mstr(b"c1")
    if password is not None:
        flags |= 0xC0
        payload += mstr(b"u") + mstr(password.encode())
    body = bytes([0, 4]) + b"MQTT" + bytes([4, flags, 0, 60]) + payload
    n, rl = len(body), b""
    while True:
        b = n % 128
        n //= 128
        rl += bytes([b | (0x80 if n else 0)])
        if not n:
            break
    out, _ = raw(port, b"\x10" + rl + body, wait=1)
    return out[3] if len(out) >= 4 and out[0] == 0x20 else None

def mcp(port, reqs):
    s = socket.create_connection(("127.0.0.1", port), timeout=3)
    f = s.makefile("rb")
    out = []
    for r in reqs:
        s.sendall((json.dumps(r) + "\n").encode())
        m = json.loads(f.readline())
        out.append("error %s %s" % (m["error"]["code"], m["error"]["message"]) if "error" in m else "result")
    s.close()
    return "|".join(out)

threading.Thread(target=backend, daemon=True).start()
log = open(os.path.join(D, "server.log"), "wb")
env = dict(os.environ, REL_SECRET=SECRET)
srv = subprocess.Popen([os.path.join(BIN, "release" + EXE)], cwd=D, stdout=log, stderr=subprocess.STDOUT, env=env)
quick = subprocess.Popen([os.path.join(BIN, "quick" + EXE)], cwd=D, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
time.sleep(3)
try:
    st, body = get(3000, "/hello/world")
    check("quick start /hello/world", st == 200 and json.loads(body) == {"message": "Hello, world"}, (st, body))

    for path, want in [("/static", {"r": "static"}), ("/hello/world", {"n": "world"}), ("/u/7/posts/99", {"id": "7", "pid": "99"}),
                       ("/u/me", {"r": "static-wins"}), ("/w/x/y", {"r": "wildcard"})]:
        st, body = get(3120, path)
        check("router " + path, st == 200 and json.loads(body) == want, (st, body))
    st, body = get(3120, "/assets/f.txt")
    check("router /assets/f.txt", st == 200 and body == b"asset-ok\n", (st, body))
    st, body = get(3120, "/nope")
    check("router /nope", st == 404, st)

    for p in ["/assets/..%2f..%2fgo.mod", "/assets/..%5c..%5cgo.mod", "/assets/%2e%2e/%2e%2e/go.mod", "/assets/C:%5cWindows%5cwin.ini",
              "/assets/f.txt%00.png", "/assets/....//....//go.mod", "/assets//etc/passwd", "/assets/../../go.mod", "/assets/%252e%252e/go.mod"]:
        st, body = get(3120, p)
        check("traversal " + p, st == 404 and b"module relcheck" not in body, (st, body[:80]))

    for name, payload in [("[ x200k", "[" * 200000), ('{"data":[ x20k', '{"data":' + "[" * 20000), ('{"data":[ x200k', '{"data":' + "[" * 200000),
                          ('{"data":[ x2M', '{"data":' + "[" * 2000000), ('{"data":{"a": x200k', '{"data":' + '{"a":' * 200000),
                          ('{"zz":[ x200k (unknown field)', '{"zz":' + "[" * 200000), ('{"zz":[ x2M (unknown field)', '{"zz":' + "[" * 2000000)]:
        b = payload.encode()
        out, _ = raw(3120, b"POST /bind HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n" % len(b) + b, wait=5)
        alive, _ = get(3120, "/static")
        check("json depth " + name, status(out) == 400 and alive == 200, (status(out), alive))

    out, closed = raw(3120, b"POST /bind HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\nGET /static HTTP/1.1\r\nHost: x\r\n\r\n")
    check("CL+TE direct: one response, closed", len(re.findall(rb"HTTP/1\.1 \d{3} ", out)) == 1 and closed, (out[:120], closed))
    for name, req in [("two Content-Length", b"POST /bind HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\nContent-Length: 3\r\n\r\n{}x"),
                      ("TE xchunked", b"POST /bind HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: xchunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n"),
                      ("TE space before colon", b"POST /bind HTTP/1.1\r\nHost: x\r\nTransfer-Encoding : chunked\r\n\r\n2\r\n{}\r\n0\r\n\r\n"),
                      ("bare LF", b"GET /static HTTP/1.1\nHost: x\n\n"),
                      ("CR in header value", b"GET /static HTTP/1.1\r\nHost: x\r\nX-A: a\rb\r\n\r\n")]:
        out, _ = raw(3120, req)
        check(name + " -> 400", status(out) == 400, out[:120])

    raw(3120, b"POST /px/clte HTTP/1.1\r\nHost: x\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\nGET /px/smuggled HTTP/1.1\r\nHost: x\r\n\r\n")
    raw(3120, b"POST /px/tecl HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\nContent-Length: 3\r\n\r\n5\r\nhello\r\n0\r\n\r\nGET /px/smuggled2 HTTP/1.1\r\nHost: x\r\n\r\n")
    for p in ["/px/clte", "/px/tecl"]:
        r = rec(p)
        ok = len(r) == 1 and hv(r[0], "content-length") == ["5"] and not hv(r[0], "transfer-encoding") and r[0].endswith(b"\r\n\r\nhello")
        check("proxy re-frames " + p, ok, r)
    check("proxy forwards no smuggled request", not rec("/px/smuggled"), rec("/px/smuggled"))
    raw(3120, b"GET /px/fold HTTP/1.1\r\nHost: x\r\nX-Fold: a\r\n b\r\nConnection: close\r\n\r\n")
    r = rec("/px/fold")
    check("obs-fold unfolded", len(r) == 1 and hv(r[0], "x-fold") == ["a b"], r)

    raw(3120, b"GET /static?token=SECRETONE HTTP/1.1 junk\r\nHost: x\r\n\r\n")
    raw(3120, b"GET /static HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer SECRETTWO\r\nBadHeaderNoColon\r\n\r\n")

    spoof = (b"X-Forwarded-For: 1.1.1.1\r\nX-Forwarded-For: 2.2.2.2\r\nX-Forwarded-Proto: https\r\nX-Forwarded-Host: evil\r\n"
             b"X-Forwarded-User: admin\r\nX-Forwarded-Port: 443\r\nX-Forwarded-Prefix: /p\r\nX_Forwarded_For: 9.9.9.9\r\n"
             b"Forwarded: for=8.8.8.8\r\nX-Real-IP: 7.7.7.7\r\nCF-Connecting-IP: 6.6.6.6\r\nTrue-Client-IP: 5.5.5.5\r\n")
    ws = b"Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
    for kind, prefix, extra in [("plain", "/px", b"Connection: close\r\n"), ("websocket", "/ws", ws)]:
        for who, port in [("untrusted", 3120), ("trusted", 3121)]:
            path = "%s/fwd-%s" % (prefix, who)
            raw(port, b"GET " + path.encode() + b" HTTP/1.1\r\nHost: x\r\n" + spoof + extra + b"\r\n", wait=1)
            r = rec(path)
            if len(r) != 1:
                check("forwarded %s %s: one upstream request" % (kind, who), False, r)
                continue
            r = r[0]
            if who == "untrusted":
                want = {"x-forwarded-for": ["127.0.0.1"], "x-forwarded-proto": ["http"], "x-forwarded-host": ["x"], "x-real-ip": ["127.0.0.1"],
                        "x-forwarded-user": [], "x-forwarded-port": [], "x-forwarded-prefix": [], "x_forwarded_for": [], "forwarded": [],
                        "cf-connecting-ip": [], "true-client-ip": []}
            else:
                want = {"x-forwarded-for": ["1.1.1.1, 2.2.2.2, 127.0.0.1"], "x-forwarded-proto": ["https"], "x-forwarded-host": ["x"],
                        "x-real-ip": ["2.2.2.2"], "x-forwarded-user": ["admin"], "x-forwarded-port": ["443"], "x-forwarded-prefix": ["/p"],
                        "x_forwarded_for": [], "forwarded": ["for=8.8.8.8"], "cf-connecting-ip": ["6.6.6.6"], "true-client-ip": ["5.5.5.5"]}
            for h, v in want.items():
                check("forwarded %s %s %s = %s" % (kind, who, h, v or "absent"), hv(r, h) == v, hv(r, h))

    check("mqtt no auth, loopback -> accepted", connack(3183) == 0, connack(3183))
    check("mqtt jwt, no token -> refused", connack(3185) == 5, connack(3185))
    check("mqtt jwt, bad token -> refused", connack(3185, "bad") == 5, connack(3185, "bad"))
    check("mqtt jwt, good token -> accepted", connack(3185, jwt()) == 0, connack(3185, jwt()))
    init = {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}}
    call = {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "t", "arguments": {}}}
    r = mcp(3184, [init, call])
    check("mcp no auth, loopback -> served", r == "result|result", r)
    r = mcp(3186, [init, call])
    check("mcp jwt, no token -> unauthorized", r == "error -32001 unauthorized|error -32001 unauthorized", r)
    r = mcp(3186, [dict(init, params={"token": jwt()}), call])
    check("mcp jwt, good token -> served", r == "result|result", r)
finally:
    srv.kill()
    quick.kill()
    srv.wait()
    quick.wait()
    log.close()

text = open(os.path.join(D, "server.log"), "rb").read()
check("log: no SECRETONE / SECRETTWO", b"SECRETONE" not in text and b"SECRETTWO" not in text, re.findall(rb".*SECRET.*", text)[:3])
check("log: MQTT local-only line once", text.count(b"[MQTT] No auth configured: only clients on this machine") == 1, text.count(b"[MQTT] No auth"))
check("log: MCP local-only line once", text.count(b"[MCP] No auth configured: only clients on this machine") == 1, text.count(b"[MCP] No auth"))
check("log: no open-mode line", b"AllowAnonymous set" not in text and b"every client is refused" not in text, "")
passed = sum(ok for _, ok in results)
print("TOTAL %d/%d PASS" % (passed, len(results)))
sys.exit(0 if passed == len(results) else 1)
