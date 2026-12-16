package autotls

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	pebbleVersion = "v2.10.3"
	tlsPort       = 3520
	httpPort      = 3521
	acmePort      = 3522
	mgmtPort      = 3523
	dnsPort       = 3524
	otherTLSPort  = 3525
)

var (
	ca     *pebble
	orders atomic.Int32
)

type pebble struct {
	dir   string
	roots *x509.CertPool
	cmd   *exec.Cmd
}

func TestMain(m *testing.M) {
	if os.Getenv("GOICHI_CHILD") == "1" {
		return
	}
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, "autotls probes:", err)
		os.Exit(1)
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	work, err := os.MkdirTemp("", "autotls-probe")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(work)
	stopDNS, err := serveDNS()
	if err != nil {
		return 0, err
	}
	defer stopDNS()
	p, err := startPebble(work, certLifetime)
	if err != nil {
		return 0, err
	}
	ca = p
	defer func() { ca.stop() }()
	code := m.Run()
	if code != 0 {
		log, _ := os.ReadFile(filepath.Join(work, "pebble.log"))
		fmt.Fprintf(os.Stderr, "pebble log:\n%s\n", log)
	}
	return code, nil
}

func startPebble(work string, lifetime time.Duration) (*pebble, error) {
	bin := filepath.Join(work, "bin")
	install := exec.Command("go", "install", "github.com/letsencrypt/pebble/v2/cmd/pebble@"+pebbleVersion)
	install.Env = append(os.Environ(), "GOBIN="+bin, "GOFLAGS=")
	if out, err := install.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("installing pebble: %v\n%s", err, out)
	}
	certPEM, keyPEM, err := selfSigned("localhost")
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(certPEM)
	certFile := filepath.Join(work, "cert.pem")
	keyFile := filepath.Join(work, "key.pem")
	if err := os.WriteFile(certFile, certPEM, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(keyFile, keyPEM, 0o600); err != nil {
		return nil, err
	}
	conf := map[string]any{"pebble": map[string]any{
		"listenAddress":                  fmt.Sprintf("127.0.0.1:%d", acmePort),
		"managementListenAddress":        fmt.Sprintf("127.0.0.1:%d", mgmtPort),
		"certificate":                    certFile,
		"privateKey":                     keyFile,
		"httpPort":                       httpPort,
		"tlsPort":                        tlsPort,
		"ocspResponderURL":               "",
		"externalAccountBindingRequired": false,
		"profiles":                       map[string]any{"default": map[string]any{"description": "probe", "validityPeriod": int(lifetime.Seconds())}},
	}}
	b, _ := json.Marshal(conf)
	confFile := filepath.Join(work, "pebble.json")
	if err := os.WriteFile(confFile, b, 0o600); err != nil {
		return nil, err
	}
	logFile, err := os.Create(filepath.Join(work, "pebble.log"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(filepath.Join(bin, "pebble"), "-config", confFile, "-dnsserver", fmt.Sprintf("127.0.0.1:%d", dnsPort))
	cmd.Env = append(os.Environ(), "PEBBLE_VA_NOSLEEP=1", "PEBBLE_WFE_NONCEREJECT=0", "PEBBLE_AUTHZREUSE=0")
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	err = cmd.Start()
	logFile.Close()
	if err != nil {
		return nil, err
	}
	p := &pebble{dir: work, roots: roots, cmd: cmd}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}, Timeout: time.Second}
	for range 100 {
		res, err := client.Get(p.directory())
		if err == nil {
			res.Body.Close()
			return p, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.stop()
	log, _ := os.ReadFile(filepath.Join(work, "pebble.log"))
	return nil, fmt.Errorf("pebble did not start\n%s", log)
}

func (p *pebble) stop() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
}

func (p *pebble) directory() string {
	return fmt.Sprintf("https://localhost:%d/dir", acmePort)
}

// client talks to Pebble and counts the new orders sent to it.
func (p *pebble) client() *http.Client {
	return &http.Client{Transport: counting{&http.Transport{TLSClientConfig: &tls.Config{RootCAs: p.roots}}}}
}

type counting struct{ next http.RoundTripper }

func (c counting) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/order-plz") {
		orders.Add(1)
	}
	return c.next.RoundTrip(r)
}

func selfSigned(name string) ([]byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{name},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), nil
}

// serveDNS answers every A query with 127.0.0.1 and every other with no
// records, over UDP and TCP, so Pebble finds the probe's servers under any
// name.
func serveDNS() (func(), error) {
	addr := fmt.Sprintf("127.0.0.1:%d", dnsPort)
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		pc.Close()
		return nil, err
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if out := dnsReply(buf[:n]); out != nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				for {
					var size [2]byte
					if _, err := io.ReadFull(c, size[:]); err != nil {
						return
					}
					msg := make([]byte, binary.BigEndian.Uint16(size[:]))
					if _, err := io.ReadFull(c, msg); err != nil {
						return
					}
					out := dnsReply(msg)
					if out == nil {
						return
					}
					_, _ = c.Write(binary.BigEndian.AppendUint16(nil, uint16(len(out))))
					_, _ = c.Write(out)
				}
			}()
		}
	}()
	return func() { pc.Close(); ln.Close() }, nil
}

func dnsReply(query []byte) []byte {
	var msg dnsmessage.Message
	if msg.Unpack(query) != nil || len(msg.Questions) == 0 {
		return nil
	}
	q := msg.Questions[0]
	reply := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: msg.ID, Response: true, Authoritative: true},
		Questions: []dnsmessage.Question{q},
	}
	if q.Type == dnsmessage.TypeA {
		reply.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 1},
			Body:   &dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}},
		}}
	}
	out, err := reply.Pack()
	if err != nil {
		return nil
	}
	return out
}
