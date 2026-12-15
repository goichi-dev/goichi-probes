package autotls

import (
	"context"
	"crypto/tls"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

const coreTLSPort = 3526

func staticConfig(t *testing.T) *tls.Config {
	t.Helper()
	certPEM, keyPEM, err := selfSigned("localhost")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS10, NextProtos: []string{"h2", "http/1.1"}}
}

func TestTLSConfigServesWithAFloor(t *testing.T) {
	conf := staticConfig(t)
	serve(t, goichi.ServerConfig{TLSConfig: conf}, coreTLSPort)
	if a := get(coreTLSPort, "localhost"); !ok(a, "localhost") {
		t.Errorf("TLSConfig must serve the main port over TLS")
	}
	old, err := tls.Dial("tcp", "127.0.0.1:3526", &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11})
	if err == nil {
		old.Close()
		t.Errorf("TLSConfig must never accept TLS below 1.2, even when the configuration allows it")
	}
	if conf.MinVersion != tls.VersionTLS10 || !slices.Equal(conf.NextProtos, []string{"h2", "http/1.1"}) {
		t.Errorf("goichi must serve a copy and leave the application's TLSConfig as it was")
	}
}

func TestTLSConfigRefusals(t *testing.T) {
	listen := func(cfg goichi.ServerConfig) error {
		show := false
		cfg.AppName = "autotls"
		cfg.ShowStartup = &show
		return goichi.New(goichi.Config{Server: cfg}).ListenGraceful("127.0.0.1:0")
	}
	if err := listen(goichi.ServerConfig{TLSConfig: staticConfig(t), TLSCertFile: "c.pem", TLSKeyFile: "k.pem"}); err == nil {
		t.Errorf("TLSConfig together with certificate files must be refused")
	}
	if err := listen(goichi.ServerConfig{TLSConfig: &tls.Config{}}); err == nil {
		t.Errorf("a TLSConfig without any certificate source must be refused")
	}
	m := manager(t, t.TempDir(), "https://127.0.0.1:1/dir", nil)
	show := false
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{AppName: "autotls", ShowStartup: &show, TLSConfig: m.TLSConfig(), Multiprocess: true, NumChildren: 1}})
	done := make(chan error, 1)
	go func() { done <- app.ListenGraceful("127.0.0.1:0") }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "ACME") {
			t.Errorf("Multiprocess with an ACME TLSConfig must be refused before any child starts")
		}
	case <-time.After(3 * time.Second):
		t.Errorf("Multiprocess with an ACME TLSConfig must be refused before any child starts")
		_ = app.Shutdown(context.Background())
	}
}
