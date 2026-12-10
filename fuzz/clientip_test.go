package fuzz

import (
	"bytes"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi/core"
)

var (
	trustedProxies = []string{"10.0.0.0/8", "fd00::/8", "192.0.2.1"}
	peerChoices    = []netip.Addr{
		netip.MustParseAddr("203.0.113.9"),
		netip.MustParseAddr("10.1.2.3"),
		netip.MustParseAddr("192.0.2.1"),
		netip.MustParseAddr("2001:db8::1"),
		netip.MustParseAddr("fd00::5"),
		netip.MustParseAddr("::ffff:10.1.2.3"),
		netip.MustParseAddr("::1"),
	}
)

func FuzzClientIP(f *testing.F) {
	quiet()
	xff, err := core.NewProxyTrust(trustedProxies, "")
	if err != nil {
		f.Fatal(err)
	}
	single, err := core.NewProxyTrust(trustedProxies, "X-Real-IP")
	if err != nil {
		f.Fatal(err)
	}
	var prefixes []netip.Prefix
	for _, p := range trustedProxies {
		if strings.Contains(p, "/") {
			prefixes = append(prefixes, netip.MustParsePrefix(p).Masked())
		} else {
			a := netip.MustParseAddr(p).Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	trusted := func(a netip.Addr) bool {
		for _, p := range prefixes {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}

	f.Add(uint8(1), "198.51.100.7, 10.0.0.1", false)
	f.Add(uint8(0), "198.51.100.7", false)
	f.Add(uint8(1), "1.1.1.1, 198.51.100.7, 10.9.9.9", false)
	f.Add(uint8(1), "198.51.100.7\n10.0.0.2", false)
	f.Add(uint8(2), "evil, 10.0.0.2", false)
	f.Add(uint8(5), "[2001:db8::9]:443", false)
	f.Add(uint8(4), "fe80::1%eth0, fd00::9", false)
	f.Add(uint8(1), "198.51.100.7", true)
	f.Add(uint8(3), "198.51.100.7", true)
	f.Add(uint8(1), ",,10.0.0.3,", false)
	f.Add(uint8(5), "198.51.100.7\n,10.0.0.4", false)
	f.Fuzz(func(t *testing.T, peerSel uint8, header string, useSingle bool) {
		peer := peerChoices[int(peerSel)%len(peerChoices)]
		trust, name := xff, "X-Forwarded-For"
		if useSingle {
			trust, name = single, "X-Real-IP"
		}
		ctx := newCtx("GET", "/", &net.TCPAddr{IP: net.IP(peer.AsSlice()), Port: 5555})
		for line := range strings.SplitSeq(header, "\n") {
			ctx.Request.Header.Add(name, line)
		}
		got := core.ClientIP(ctx, trust)
		conn := peer.Unmap()

		if !got.IsValid() || got.Zone() != "" || got.Is4In6() {
			t.Fatalf("ClientIP returned an address with a zone, a 4in6 form or none%s", detail("%v", got))
		}
		c := &core.Context{RequestCtx: ctx, Proxies: trust}
		if c.FromTrustedProxy() != trusted(conn) {
			t.Fatal("FromTrustedProxy disagrees with the trusted proxy list")
		}
		if !trusted(conn) {
			if got != conn {
				t.Fatalf("a client that is not a trusted proxy set its own address%s", detail("got %v, peer %v", got, conn))
			}
			return
		}
		if useSingle {
			want := conn
			if a, ok := headerAddr(ctx.Request.Header.Peek(name)); ok {
				want = a
			}
			if got != want {
				t.Fatalf("ClientIP did not take the trusted proxy's header%s", detail("got %v, want %v", got, want))
			}
			return
		}

		var entries [][]byte
		for _, line := range ctx.Request.Header.PeekAll(name) {
			if len(line) > 0 {
				entries = append(entries, bytes.Split(line, []byte(","))...)
			}
		}
		want := conn
		cut := -1
		for i := len(entries) - 1; i >= 0; i-- {
			a, ok := headerAddr(entries[i])
			if !ok {
				cut = i
				break
			}
			want = a
			if !trusted(a) {
				cut = i
				break
			}
		}
		if got != want {
			t.Fatalf("ClientIP is not the first untrusted hop from the right%s", detail("got %v, want %v", got, want))
		}
		if got != conn {
			found := false
			for j := max(cut, 0); j < len(entries); j++ {
				if a, ok := headerAddr(entries[j]); ok && a == got {
					found = true
				}
			}
			if !found {
				t.Fatal("ClientIP took an address from the part of the header the client controls")
			}
		}
	})
}

func headerAddr(b []byte) (netip.Addr, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return netip.Addr{}, false
	}
	a, err := netip.ParseAddr(string(b))
	if err != nil {
		ap, perr := netip.ParseAddrPort(string(b))
		if perr != nil {
			return netip.Addr{}, false
		}
		a = ap.Addr()
	}
	return a.WithZone("").Unmap(), true
}
