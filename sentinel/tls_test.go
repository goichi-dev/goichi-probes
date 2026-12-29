package sentinel

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/session/redisstore"
	"github.com/redis/go-redis/v9"
)

// certificates puts ca.pem, cert.pem and key.pem for 127.0.0.1 into dir and returns a
// configuration for both sides: a client that trusts them and a server that shows them.
func certificates(t *testing.T, dir string) *tls.Config {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, kind string, der []byte) []byte {
		text := pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
		must(os.WriteFile(filepath.Join(dir, name), text, 0o600))
		return text
	}
	from, until := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "probe CA"}, NotBefore: from, NotAfter: until,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	must(err)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "probe node"}, NotBefore: from, NotAfter: until,
		KeyUsage: x509.KeyUsageDigitalSignature, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	must(err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	must(err)

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(write("ca.pem", "CERTIFICATE", caDER))
	pair, err := tls.X509KeyPair(write("cert.pem", "CERTIFICATE", leafDER), write("key.pem", "PRIVATE KEY", keyDER))
	must(err)
	return &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
}

// heard keeps what clients send to a listener, as it is after TLS when that is spoken.
type heard struct {
	net.Listener
	mu   sync.Mutex
	what bytes.Buffer
	came int
}

type heardConn struct {
	net.Conn
	by *heard
}

func (h *heard) Accept() (net.Conn, error) {
	c, err := h.Listener.Accept()
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.came++
	h.mu.Unlock()
	return &heardConn{c, h}, nil
}

func (c *heardConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.by.mu.Lock()
	c.by.what.Write(p[:n])
	c.by.mu.Unlock()
	return n, err
}

// Over TLS a server that cannot show the right certificate gets no password, whether it
// stands where a Sentinel should be or where a Sentinel says that the master is.
func TestNoPasswordForAnImpostor(t *testing.T) {
	trusted, other := certificates(t, t.TempDir()), certificates(t, t.TempDir())
	for _, as := range []string{"Sentinel", "master"} {
		for _, shows := range []string{"the right certificate", "another certificate", "no TLS"} {
			t.Run(as+" with "+shows, func(t *testing.T) {
				listen := func(config *tls.Config) *heard {
					l, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					if config != nil {
						l = tls.NewListener(l, config)
					}
					return &heard{Listener: l}
				}
				impostor := listen(map[string]*tls.Config{"the right certificate": trusted, "another certificate": other}[shows])
				host, port, _ := net.SplitHostPort(impostor.Addr().String())
				reply := fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(host), host, len(port), port)
				serve(t, impostor, reply)
				sentinel, secret := impostor, sentinelPass
				if as == "master" {
					sentinel, secret = listen(trusted), redisPass
					serve(t, sentinel, reply)
				}

				c := &cluster{t: t, secure: trusted, sentinels: []string{sentinel.Addr().String()}}
				rdb := c.client()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				err := redisstore.New(rdb).Set(ctx, "s", []byte("x"), time.Minute)

				impostor.mu.Lock()
				defer impostor.mu.Unlock()
				if impostor.came == 0 {
					t.Fatalf("no connection came to the %s: %v", as, err)
				}
				got := bytes.Contains(impostor.what.Bytes(), []byte(secret))
				if right := shows == "the right certificate"; got != right {
					t.Fatalf("the %s got the password: %v, want %v; error %v", as, got, right, err)
				} else if !right && err == nil {
					t.Fatal("a write to an impostor worked")
				}
				if err != nil && (strings.Contains(err.Error(), redisPass) || strings.Contains(err.Error(), sentinelPass)) {
					t.Fatal("a password is in the error")
				}
			})
		}
	}
}

// A client without TLS does not get through to nodes that speak TLS only.
func TestClearTextIsRefused(t *testing.T) {
	c := startCluster(t, true)
	plain := redis.NewClient(&redis.Options{Addr: c.addrs[0], Password: redisPass, MaxRetries: -1, ReadTimeout: time.Second})
	defer plain.Close()
	if err := plain.Ping(context.Background()).Err(); err == nil {
		t.Fatal("a node of the TLS cluster answered in clear text")
	}
}
