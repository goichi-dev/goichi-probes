import os, re, socket, subprocess, sys, threading, time, base64, hashlib
BIN = os.environ["PROBE_BIN"]
EXE = os.environ.get("PROBE_EXE", "")
seen, lock = {}, threading.Lock()

def serve(c, name):
    c.settimeout(3)
    try:
        data = b""
        while b"\r\n\r\n" not in data:
            chunk = c.recv(65536)
            if not chunk:
                return
            data += chunk
        path = data.split(b"\r\n", 1)[0].split(b" ")[1].decode()
        with lock:
            seen[path] = name
        if re.search(rb"(?im)^upgrade:\s*websocket", data):
            key = re.search(rb"(?im)^sec-websocket-key:\s*(\S+)", data).group(1)
            acc = base64.b64encode(hashlib.sha1(key + b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest())
            c.sendall(b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + acc + b"\r\n\r\n")
            time.sleep(0.2)
        else:
            c.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
    except Exception:
        pass
    finally:
        c.close()

def backend(port, name):
    s = socket.socket()
    s.bind(("127.0.0.1", port))
    s.listen(64)
    while True:
        c, _ = s.accept()
        threading.Thread(target=serve, args=(c, name), daemon=True).start()

def send(req):
    s = socket.create_connection(("127.0.0.1", 3130), timeout=3)
    s.sendall(req)
    s.settimeout(1)
    try:
        while s.recv(65536):
            pass
    except socket.timeout:
        pass
    s.close()

for port, name in [(3191, "b1"), (3192, "b2")]:
    threading.Thread(target=backend, args=(port, name), daemon=True).start()
p = subprocess.Popen([os.path.join(BIN, "ipv6" + EXE)], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
ok_all = True
try:
    for line in p.stdout:
        line = line.rstrip()
        if line == "READY":
            break
        print(line)
        if line.startswith(("PASS", "FAIL")):
            ok_all &= line.startswith("PASS")
    time.sleep(1)
    ws = b"Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
    pairs = []
    for i in range(12):
        ip = "203.0.113.%d" % (i + 1)
        send(b"GET /lb/h%d HTTP/1.1\r\nHost: x\r\nX-Forwarded-For: %s\r\nConnection: close\r\n\r\n" % (i, ip.encode()))
        send(b"GET /lb/w%d HTTP/1.1\r\nHost: x\r\nX-Forwarded-For: %s\r\n" % (i, ip.encode()) + ws + b"\r\n")
        time.sleep(0.1)
        with lock:
            pairs.append((ip, seen.get("/lb/h%d" % i), seen.get("/lb/w%d" % i)))
    same = sum(1 for _, h, w in pairs if h and h == w)
    spread = len({w for _, _, w in pairs if w})
    print(("PASS" if same == len(pairs) else "FAIL") + " ip-hash: WebSocket lands on the HTTP backend for %d/%d client IPs" % (same, len(pairs)))
    print(("PASS" if spread == 2 else "FAIL") + " ip-hash: WebSocket clients spread over %d backend(s)" % spread)
    ok_all &= same == len(pairs) and spread == 2
finally:
    p.kill()
    p.wait()
print("ALL PASS" if ok_all else "SOME FAILED")
sys.exit(0 if ok_all else 1)
