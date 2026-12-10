package fuzz

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"hash"
	"io"
	"math"
	"math/big"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/middleware"
)

const (
	jwtSecret = "fuzz-secret-0123456789abcdef0123"
	jwtIssuer = "https://issuer.example"
	jwtExp    = `"exp":4102444800`
)

var (
	b64        = base64.RawURLEncoding
	rsaJWTAlgs = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512"}
	signerKeys = []struct{ key, alg string }{
		{"secret", "HS256"}, {"secret", "HS384"}, {"secret", "HS512"}, {},
		{"rsa", "RS256"}, {"rsa", "PS256"}, {"ec256", "ES256"}, {"ec384", "ES384"}, {"ed", "EdDSA"},
		{}, {}, {}, {},
	}
	jwtKeysOnce = sync.OnceValue(newJWTKeys)
)

type jwtKeys struct {
	rsa, weak    *rsa.PrivateKey
	ec256, ec384 *ecdsa.PrivateKey
	ed           ed25519.PrivateKey
	verifiers    [3]*middleware.JWTVerifier
}

type jwkEntry struct {
	key  string
	algs []string
}

type staticTransport []byte

func (b staticTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
		Request:    r,
	}, nil
}

func FuzzJWT(f *testing.F) {
	quiet()
	k := jwtKeysOnce()
	valid := []struct {
		hdr, claims         string
		signer, cfg, jwkSet uint8
	}{
		{`{"alg":"HS256","typ":"JWT"}`, `{"sub":"u1","iss":"` + jwtIssuer + `","aud":"api",` + jwtExp + `}`, 0, 0, 0},
		{`{"alg":"HS512"}`, `{"iss":"` + jwtIssuer + `","aud":["x","api"],` + jwtExp + `}`, 2, 0, 0},
		{`{"alg":"RS256","kid":"rsa"}`, `{` + jwtExp + `}`, 4, 1, 0},
		{`{"alg":"PS256","kid":"rsa"}`, `{` + jwtExp + `}`, 5, 1, 0},
		{`{"alg":"ES256","kid":"ec"}`, `{` + jwtExp + `}`, 6, 1, 0},
		{`{"alg":"EdDSA","kid":"ed"}`, `{` + jwtExp + `}`, 8, 1, 0},
		{`{"alg":"ES384"}`, `{` + jwtExp + `}`, 7, 2, 0},
		{`{"alg":"RS256","kid":"j1"}`, `{` + jwtExp + `}`, 4, 3, 0b0000_0011},
		{`{"alg":"ES256","kid":"j2"}`, `{` + jwtExp + `}`, 6, 3, 0b0000_0100},
		{`{"alg":"EdDSA","kid":"j3"}`, `{"nbf":1,` + jwtExp + `}`, 8, 3, 0b0001_0000},
	}
	for _, s := range valid {
		f.Add(s.hdr, s.claims, s.signer, s.cfg, s.jwkSet)
		v, _ := k.verifier(s.cfg, s.jwkSet)
		if _, reason := v.Verify(k.token(s.hdr, s.claims, s.signer)); reason != "" {
			f.Fatalf("harness: a valid token was refused (%s, cfg %d): %s", s.hdr, s.cfg, reason)
		}
	}
	f.Add(`{"alg":"none"}`, `{`+jwtExp+`}`, uint8(9), uint8(0), uint8(0))
	f.Add(`{"alg":"HS256","kid":"rsa"}`, `{`+jwtExp+`}`, uint8(10), uint8(1), uint8(0))
	f.Add(`{"alg":"HS256"}`, `{`+jwtExp+`}`, uint8(11), uint8(2), uint8(0))
	f.Add(`{"alg":"ES384","kid":"other"}`, `{`+jwtExp+`}`, uint8(7), uint8(2), uint8(0))
	f.Add(`{"alg":"HS256","kid":"j4"}`, `{`+jwtExp+`}`, uint8(0), uint8(3), uint8(0b0010_0001))
	f.Add(`{"alg":"RS256","kid":"j5"}`, `{`+jwtExp+`}`, uint8(12), uint8(3), uint8(0b0100_0001))
	f.Add(`{"alg":"ES256","kid":"j2"}`, `{`+jwtExp+`}`, uint8(6), uint8(3), uint8(0b0000_1100))
	f.Add(`{"alg":"RS256","kid":"j1"}`, `{`+jwtExp+`}`, uint8(4), uint8(3), uint8(0b1000_0001))
	f.Add(`{"alg":"HS256"}`, `{"iss":"`+jwtIssuer+`","aud":"api","exp":1}`, uint8(0), uint8(0), uint8(0))
	f.Add(`{"alg":"HS256"}`, `{"iss":"`+jwtIssuer+`","aud":"api","exp":"4102444800"}`, uint8(0), uint8(0), uint8(0))
	f.Add(`{"alg":"RS256","kid":["rsa"]}`, `{`+jwtExp+`}`, uint8(4), uint8(1), uint8(0))
	f.Add(`{"alg":"HS256"}`, `{"iss":"`+jwtIssuer+`","aud":"api","nbf":4102444800,`+jwtExp+`}`, uint8(0), uint8(0), uint8(0))

	f.Fuzz(func(t *testing.T, hdr, claims string, signer, cfg, jwkSet uint8) {
		v, usable := k.verifier(cfg, jwkSet)
		if _, reason := v.Verify(k.token(hdr, claims, signer)); reason != "" {
			return
		}
		var h, cl map[string]any
		if json.Unmarshal([]byte(hdr), &h) != nil || json.Unmarshal([]byte(claims), &cl) != nil {
			t.Fatal("a token whose header or claims are not a JSON object was accepted")
		}
		alg, _ := h["alg"].(string)
		key, algs := expectedJWTKey(cfg%4, h, usable)
		if sk := signerKeys[signer%13]; sk.key == "" || sk.key != key || sk.alg != alg || !slices.Contains(algs, alg) {
			t.Fatalf("a token not signed by the key and algorithm its header selects was accepted%s", detail("cfg %d signer %d header %s", cfg%4, signer%13, hdr))
		}
		now := time.Now()
		if exp, ok := numericDate(cl, "exp"); !ok || exp.IsZero() || !now.Add(-5*time.Second).Before(exp) {
			t.Fatal("a token without an exp in the future was accepted")
		}
		if nbf, ok := numericDate(cl, "nbf"); !ok || nbf.After(now.Add(5*time.Second)) {
			t.Fatal("a token with a malformed or future nbf was accepted")
		}
		if cfg%4 == 0 {
			if iss, _ := cl["iss"].(string); iss != jwtIssuer {
				t.Fatal("a token from another issuer was accepted")
			}
			if !hasAudience(cl["aud"], "api") {
				t.Fatal("a token for another audience was accepted")
			}
		}
	})
}

func newJWTKeys() *jwtKeys {
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	k := &jwtKeys{}
	var err error
	k.rsa, err = rsa.GenerateKey(rand.Reader, 2048)
	must(err)
	k.weak, err = rsa.GenerateKey(rand.Reader, 1024)
	must(err)
	k.ec256, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(err)
	k.ec384, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	must(err)
	_, k.ed, err = ed25519.GenerateKey(rand.Reader)
	must(err)
	cfgs := []middleware.JWTConfig{
		{Secret: jwtSecret, Issuer: jwtIssuer, Audience: "api"},
		{Keys: map[string]crypto.PublicKey{"rsa": &k.rsa.PublicKey, "ec": &k.ec256.PublicKey, "ed": k.ed.Public()}},
		{PublicKey: &k.ec384.PublicKey},
	}
	for i, cfg := range cfgs {
		k.verifiers[i], err = middleware.NewJWTVerifier(cfg)
		must(err)
	}
	return k
}

func (k *jwtKeys) token(hdr, claims string, signer uint8) string {
	input := b64.EncodeToString([]byte(hdr)) + "." + b64.EncodeToString([]byte(claims))
	return input + "." + b64.EncodeToString(k.sign(signer, []byte(input)))
}

func (k *jwtKeys) sign(signer uint8, input []byte) []byte {
	d256 := sha256.Sum256(input)
	switch signer % 13 {
	case 0:
		return mac(sha256.New, []byte(jwtSecret), input)
	case 1:
		return mac(sha512.New384, []byte(jwtSecret), input)
	case 2:
		return mac(sha512.New, []byte(jwtSecret), input)
	case 3:
		return mac(sha256.New, []byte("not-the-secret"), input)
	case 4:
		s, _ := rsa.SignPKCS1v15(nil, k.rsa, crypto.SHA256, d256[:])
		return s
	case 5:
		s, _ := rsa.SignPSS(rand.Reader, k.rsa, crypto.SHA256, d256[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		return s
	case 6:
		return ecSign(k.ec256, d256[:], 32)
	case 7:
		d := sha512.Sum384(input)
		return ecSign(k.ec384, d[:], 48)
	case 8:
		return ed25519.Sign(k.ed, input)
	case 9:
		return nil
	case 10:
		der, _ := x509.MarshalPKIXPublicKey(&k.rsa.PublicKey)
		return mac(sha256.New, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), input)
	case 11:
		pub, _ := k.ec384.PublicKey.Bytes()
		return mac(sha256.New, pub, input)
	}
	s, _ := rsa.SignPKCS1v15(nil, k.weak, crypto.SHA256, d256[:])
	return s
}

func (k *jwtKeys) verifier(cfg, jwkSet uint8) (*middleware.JWTVerifier, map[string]jwkEntry) {
	if c := cfg % 4; c < 3 {
		return k.verifiers[c], nil
	}
	doc, usable := k.jwks(jwkSet)
	v, err := middleware.NewJWTVerifier(middleware.JWTConfig{
		JWKSURL:    "https://idp.example/.well-known/jwks.json",
		JWKSClient: &http.Client{Transport: staticTransport(doc)},
	})
	if err != nil {
		panic(err)
	}
	return v, usable
}

func (k *jwtKeys) jwks(set uint8) ([]byte, map[string]jwkEntry) {
	var keys []map[string]string
	usable := map[string]jwkEntry{}
	rsaJWK := func(kid string, key *rsa.PrivateKey) map[string]string {
		return map[string]string{"kty": "RSA", "kid": kid, "n": b64.EncodeToString(key.N.Bytes()), "e": b64.EncodeToString(big.NewInt(int64(key.E)).Bytes())}
	}
	if set&1 != 0 {
		e := rsaJWK("j1", k.rsa)
		switch {
		case set&128 != 0:
			e["alg"] = "ES256"
		case set&2 != 0:
			e["alg"] = "RS256"
			usable["j1"] = jwkEntry{"rsa", []string{"RS256"}}
		default:
			usable["j1"] = jwkEntry{"rsa", rsaJWTAlgs}
		}
		keys = append(keys, e)
	}
	if set&4 != 0 {
		pub, _ := k.ec256.PublicKey.Bytes()
		e := map[string]string{"kty": "EC", "kid": "j2", "crv": "P-256", "x": b64.EncodeToString(pub[1:33]), "y": b64.EncodeToString(pub[33:]), "use": "sig"}
		if set&8 != 0 {
			e["use"] = "enc"
		} else {
			usable["j2"] = jwkEntry{"ec256", []string{"ES256"}}
		}
		keys = append(keys, e)
	}
	if set&16 != 0 {
		keys = append(keys, map[string]string{"kty": "OKP", "crv": "Ed25519", "kid": "j3", "x": b64.EncodeToString(k.ed.Public().(ed25519.PublicKey))})
		usable["j3"] = jwkEntry{"ed", []string{"EdDSA"}}
	}
	if set&32 != 0 {
		keys = append(keys, map[string]string{"kty": "oct", "kid": "j4", "alg": "HS256", "k": b64.EncodeToString([]byte(jwtSecret))})
	}
	if set&64 != 0 {
		keys = append(keys, rsaJWK("j5", k.weak))
	}
	doc, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		panic(err)
	}
	return doc, usable
}

func expectedJWTKey(cfg uint8, h map[string]any, usable map[string]jwkEntry) (string, []string) {
	switch cfg {
	case 0:
		return "secret", []string{"HS256", "HS384", "HS512"}
	case 2:
		return "ec384", []string{"ES384"}
	}
	kid, ok := h["kid"].(string)
	if !ok || kid == "" {
		return "", nil
	}
	if cfg == 3 {
		e := usable[kid]
		return e.key, e.algs
	}
	switch kid {
	case "rsa":
		return "rsa", rsaJWTAlgs
	case "ec":
		return "ec256", []string{"ES256"}
	case "ed":
		return "ed", []string{"EdDSA"}
	}
	return "", nil
}

func numericDate(claims map[string]any, name string) (time.Time, bool) {
	v, ok := claims[name]
	if !ok {
		return time.Time{}, true
	}
	f, ok := v.(float64)
	if !ok {
		return time.Time{}, false
	}
	if f == 0 {
		return time.Time{}, true
	}
	round, frac := math.Modf(f)
	return time.Unix(int64(round), int64(frac*1e9)).Truncate(time.Second), true
}

func hasAudience(aud any, want string) bool {
	switch a := aud.(type) {
	case string:
		return a == want
	case []any:
		for _, x := range a {
			if s, ok := x.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func mac(h func() hash.Hash, key, input []byte) []byte {
	m := hmac.New(h, key)
	m.Write(input)
	return m.Sum(nil)
}

func ecSign(key *ecdsa.PrivateKey, digest []byte, size int) []byte {
	r, s, err := ecdsa.Sign(rand.Reader, key, digest)
	if err != nil {
		panic(err)
	}
	out := make([]byte, 2*size)
	r.FillBytes(out[:size])
	s.FillBytes(out[size:])
	return out
}
