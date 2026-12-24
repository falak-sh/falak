package transport

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/OthmanHaba/falak/agent/internal/enroll"
)

const renewalAgentID = "01J9Z8Y7X6W5V4T3S2R1Q0P9N8"

// certPlane is a control plane that records the client certificate (fingerprint) of every request and refuses the
// revoked ones, like Fleet's AuthenticateAgent behind the edge.
type certPlane struct {
	key *ecdsa.PrivateKey
	ca  *x509.Certificate
	srv *httptest.Server

	mu      sync.Mutex
	seen    []string          // "<path> <fingerprint>"
	refused map[string]string // fingerprint → 401 reason
	bodies  []string

	entered chan string   // path of a request that is being held
	release chan struct{} // closed to let held requests finish
}

func newCertPlane(t *testing.T) *certPlane {
	t.Helper()
	p := &certPlane{refused: map[string]string{}, entered: make(chan string, 8), release: make(chan struct{})}
	p.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Falak CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(1000 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &p.key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	p.ca, _ = x509.ParseCertificate(der)
	sk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	sder, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, p.ca, &sk.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	cas := x509.NewCertPool()
	cas.AddCert(p.ca)
	p.srv = httptest.NewUnstartedServer(p)
	p.srv.EnableHTTP2 = true
	p.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	p.srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: cas, Certificates: []tls.Certificate{{Certificate: [][]byte{sder}, PrivateKey: sk}}}
	p.srv.StartTLS()
	t.Cleanup(p.srv.Close)
	return p
}

func (p *certPlane) sign(t *testing.T, csrPEM []byte, cn string, validity time.Duration) []byte {
	t.Helper()
	blk, _ := pem.Decode(csrPEM)
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn}, NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(validity), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, p.ca, csr.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// identity writes an enrolled identity (a certificate with 10 days left) to a new directory and loads it.
func (p *certPlane) identity(t *testing.T) (*enroll.Identity, enroll.Paths) {
	t.Helper()
	paths := enroll.Paths{Dir: t.TempDir()}
	key, csr, err := enroll.NewKeyAndCSR(renewalAgentID)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := enroll.MarshalKey(key)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(enroll.State{AgentID: renewalAgentID, Endpoints: enroll.Endpoints{API: p.srv.URL}})
	for path, data := range map[string][]byte{
		paths.Key(): keyPEM, paths.Cert(): p.sign(t, csr, renewalAgentID, 10*24*time.Hour), paths.State(): state,
		paths.CA(): pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.ca.Raw}),
	} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return loadIdentity(t, paths), paths
}

func loadIdentity(t *testing.T, paths enroll.Paths) *enroll.Identity {
	t.Helper()
	id, err := enroll.Load(paths)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// renew gives id a 90-day certificate, in memory and on disk.
func (p *certPlane) renew(t *testing.T, id *enroll.Identity) {
	t.Helper()
	if err := id.Renew(context.Background(), func(_ context.Context, csr []byte) ([]byte, error) {
		return p.sign(t, csr, renewalAgentID, 90*24*time.Hour), nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (p *certPlane) refuse(fingerprint, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refused[fingerprint] = reason
}

// requests returns the fingerprints that requested path, in order.
func (p *certPlane) requests(path string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, s := range p.seen {
		if got, fp, _ := strings.Cut(s, " "); got == path {
			out = append(out, fp)
		}
	}
	return out
}

func (p *certPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sum := sha256.Sum256(r.TLS.PeerCertificates[0].Raw)
	fp := hex.EncodeToString(sum[:])
	p.mu.Lock()
	p.seen = append(p.seen, r.URL.Path+" "+fp)
	reason := p.refused[fp]
	p.mu.Unlock()
	if reason != "" {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "Expired or revoked client certificate.", "error": reason})
		return
	}
	switch r.URL.Path {
	case "/commands": // a long poll
		p.entered <- r.URL.Path
		<-p.release
		_, _ = io.WriteString(w, `{"commands":[{"id":"01J","type":"system.exec"}]}`)
	case "/stream": // a response that is still being written
		_, _ = io.WriteString(w, "first,")
		_ = http.NewResponseController(w).Flush()
		p.entered <- r.URL.Path
		<-p.release
		_, _ = io.WriteString(w, "last")
	case "/upload": // a request body that is still being sent
		p.entered <- r.URL.Path
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = w.Write(b)
	case "/ws":
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil || c.Write(r.Context(), typ, b) != nil {
				return
			}
		}
	default:
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.bodies = append(p.bodies, string(b))
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}

func get(t *testing.T, hc *http.Client, url string) {
	t.Helper()
	resp, err := hc.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// identityClients are the HTTP clients that present the agent's certificate.
var identityClients = map[string]func(p *certPlane, id *enroll.Identity) *http.Client{
	"agent API":      func(p *certPlane, id *enroll.Identity) *http.Client { return New(p.srv.URL, id).hc },
	"terminal relay": func(_ *certPlane, id *enroll.Identity) *http.Client { return NewHTTP1Client(id) },
}

// apps-1, 2026-12-16: the certificate was renewed, but the running agent kept its connection, and with it the old
// certificate, until the control plane revoked that one a week later.
func TestRequestsAfterARenewalUseTheNewCertificate(t *testing.T) {
	for name, client := range identityClients {
		t.Run(name, func(t *testing.T) {
			p := newCertPlane(t)
			id, _ := p.identity(t)
			hc := client(p, id)
			old := id.Fingerprint()
			get(t, hc, p.srv.URL+"/a")
			p.renew(t, id)
			for i := 0; i < 3; i++ {
				get(t, hc, p.srv.URL+"/b")
			}
			if got := p.requests("/a"); len(got) != 1 || got[0] != old {
				t.Fatalf("before the renewal: %v, want %s", got, old)
			}
			for i, fp := range p.requests("/b") {
				if fp != id.Fingerprint() {
					t.Errorf("request %d after the renewal used certificate %.8s, want the new one %.8s (old %.8s)", i+1, fp, id.Fingerprint(), old)
				}
			}
		})
	}
}

// A long poll, an upload and a streamed response that are in progress when the certificate is renewed run to their
// end on their old connection, while requests started meanwhile use the new certificate.
func TestARenewalDoesNotCutRequestsInProgress(t *testing.T) {
	for name, client := range identityClients {
		t.Run(name, func(t *testing.T) {
			p := newCertPlane(t)
			id, _ := p.identity(t)
			hc := client(p, id)
			old := id.Fingerprint()

			type result struct{ path, body string }
			results := make(chan result, 3)
			do := func(path string, body io.Reader) {
				method := http.MethodGet
				if body != nil {
					method = http.MethodPost
				}
				req, _ := http.NewRequest(method, p.srv.URL+path, body)
				resp, err := hc.Do(req)
				if err != nil {
					results <- result{path, err.Error()}
					return
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				if err != nil {
					b = []byte(err.Error())
				}
				results <- result{path, string(b)}
			}
			pr, pw := io.Pipe()
			go do("/commands", nil)
			go do("/stream", nil)
			go do("/upload", pr)
			if _, err := io.WriteString(pw, "first,"); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				<-p.entered
			}

			p.renew(t, id)
			get(t, hc, p.srv.URL+"/b")
			if got := p.requests("/b"); len(got) != 1 || got[0] != id.Fingerprint() {
				t.Errorf("a request started after the renewal did not use the new certificate")
			}

			_, _ = io.WriteString(pw, "last")
			pw.Close()
			close(p.release)
			want := map[string]string{"/commands": `{"commands":[{"id":"01J","type":"system.exec"}]}`, "/stream": "first,last", "/upload": "first,last"}
			for i := 0; i < 3; i++ {
				select {
				case r := <-results:
					if r.body != want[r.path] {
						t.Errorf("%s was cut: %q", r.path, r.body)
					}
					if got := p.requests(r.path); len(got) != 1 || got[0] != old {
						t.Errorf("%s: requested %d times, want once with the old certificate", r.path, len(got))
					}
				case <-time.After(10 * time.Second):
					t.Fatal("a request in progress never finished")
				}
			}
		})
	}
}

// The terminal relay's WebSocket outlives a renewal; the next one is opened with the new certificate.
func TestARenewalKeepsAnOpenTerminal(t *testing.T) {
	p := newCertPlane(t)
	id, _ := p.identity(t)
	hc := identityClients["terminal relay"](p, id)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func() *websocket.Conn {
		c, _, err := websocket.Dial(ctx, p.srv.URL+"/ws", &websocket.DialOptions{HTTPClient: hc})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	echo := func(c *websocket.Conn) {
		if err := c.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
			t.Fatal(err)
		}
		if _, b, err := c.Read(ctx); err != nil || string(b) != "hi" {
			t.Fatalf("%q %v", b, err)
		}
	}
	old := id.Fingerprint()
	first := dial()
	defer first.CloseNow()
	echo(first)
	p.renew(t, id)
	second := dial()
	defer second.CloseNow()
	echo(second)
	echo(first)
	if got := p.requests("/ws"); len(got) != 2 || got[0] != old || got[1] != id.Fingerprint() {
		t.Fatalf("terminal certificates %v, want the old then the new one", got)
	}
}

// The certificate on disk was renewed behind this process's back: a refusal of the old one is healed by loading it.
func TestARefusedCertificateIsReloadedFromDisk(t *testing.T) {
	for _, reason := range []string{"certificate_expired", "certificate_revoked"} {
		t.Run(reason, func(t *testing.T) {
			p := newCertPlane(t)
			id, paths := p.identity(t)
			c := New(p.srv.URL, id)
			old := id.Fingerprint()
			if err := c.PostInsights(context.Background(), []byte("one")); err != nil {
				t.Fatal(err)
			}
			other := loadIdentity(t, paths)
			p.renew(t, other)
			p.refuse(old, reason)

			if err := c.PostInsights(context.Background(), []byte("two")); err != nil {
				t.Fatalf("not healed: %v", err)
			}
			if got := p.requests("/insights"); len(got) != 3 || got[1] != old || got[2] != other.Fingerprint() {
				t.Fatalf("%d requests, want: ok, refused, sent again with the new certificate", len(got))
			}
			if got := strings.Join(p.bodies, " "); got != "one two" {
				t.Fatalf("bodies %q: the body must be sent again", got)
			}
		})
	}
}

func TestARefusedCertificateIsRetriedOnlyWithANewerOne(t *testing.T) {
	refused := func(t *testing.T, err error, reason string) {
		t.Helper()
		var se *StatusError
		if !errors.As(err, &se) || se.Code != 401 || se.Reason != reason {
			t.Fatalf("want the 401 %s, got %v", reason, err)
		}
	}
	t.Run("nothing newer on disk", func(t *testing.T) {
		p := newCertPlane(t)
		id, _ := p.identity(t)
		p.refuse(id.Fingerprint(), "certificate_revoked")
		refused(t, New(p.srv.URL, id).PostInsights(context.Background(), []byte("x")), "certificate_revoked")
		if n := len(p.requests("/insights")); n != 1 {
			t.Fatalf("%d requests, want 1", n)
		}
	})
	t.Run("the newer one is refused too", func(t *testing.T) {
		p := newCertPlane(t)
		id, paths := p.identity(t)
		other := loadIdentity(t, paths)
		p.renew(t, other)
		p.refuse(id.Fingerprint(), "certificate_expired")
		p.refuse(other.Fingerprint(), "certificate_revoked")
		refused(t, New(p.srv.URL, id).PostInsights(context.Background(), []byte("x")), "certificate_revoked")
		if n := len(p.requests("/insights")); n != 2 {
			t.Fatalf("%d requests, want 2", n)
		}
	})
	t.Run("another reason", func(t *testing.T) {
		p := newCertPlane(t)
		id, paths := p.identity(t)
		p.renew(t, loadIdentity(t, paths))
		p.refuse(id.Fingerprint(), ReasonAgentRevoked)
		refused(t, New(p.srv.URL, id).PostInsights(context.Background(), []byte("x")), ReasonAgentRevoked)
		if n := len(p.requests("/insights")); n != 1 {
			t.Fatalf("%d requests, want 1", n)
		}
	})
}
