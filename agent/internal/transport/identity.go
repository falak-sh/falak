package transport

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// Identity is the agent's client certificate (enroll.Identity), which changes while the agent runs.
type Identity interface {
	// TLSConfig presents the current certificate.
	TLSConfig() *tls.Config
	// Fingerprint identifies the current certificate.
	Fingerprint() string
	// Reload loads the certificate on disk when it is newer than the current one, and reports whether it did.
	Reload() (bool, error)
}

// Reasons of a 401 that a newer certificate can heal (contracts/agent-protocol/README.md).
const (
	ReasonCertificateExpired = "certificate_expired"
	ReasonCertificateRevoked = "certificate_revoked"
)

// identityTransport sends every request on a connection that was opened with the identity's current certificate. A
// certificate is only presented in a TLS handshake, so a connection in constant use (the long poll) would keep the
// one it was opened with for as long as it lives, past the day the control plane revokes it. Once the certificate has
// changed, the next request gets a new http.Transport; requests in progress finish on the old one, whose connections
// close when they become idle.
type identityTransport struct {
	id    Identity
	build func(*tls.Config) *http.Transport

	mu          sync.Mutex
	current     *http.Transport
	fingerprint string // the certificate current was built for; its connections present this one or a later one
}

func newIdentityTransport(id Identity, build func(*tls.Config) *http.Transport) *identityTransport {
	return &identityTransport{id: id, build: build}
}

// use returns the transport for the current certificate, and that certificate's fingerprint.
func (t *identityTransport) use() (*http.Transport, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if fp := t.id.Fingerprint(); t.current == nil || fp != t.fingerprint {
		if t.current != nil {
			t.current.CloseIdleConnections()
		}
		t.current, t.fingerprint = t.build(t.id.TLSConfig()), fp
	}
	return t.current, t.fingerprint
}

// RoundTrip implements http.RoundTripper. A request whose certificate was refused as expired or revoked is sent once
// more when there is a newer one: on disk, or loaded since the connection was opened.
func (t *identityTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tr, used := t.use()
	resp, err := tr.RoundTrip(req)
	if err != nil || !certificateRefused(resp) || !t.renewedSince(used) {
		return resp, err
	}
	again := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return resp, nil // cannot be sent twice; the next request uses the new certificate
		}
		body, err := req.GetBody()
		if err != nil {
			return resp, nil
		}
		again.Body = body
	}
	resp.Body.Close()
	tr, _ = t.use()
	return tr.RoundTrip(again)
}

// renewedSince reports whether the identity now has another certificate than used, loading a newer one from disk if
// need be. An unreadable identity on disk leaves the refusal as the error to report.
func (t *identityTransport) renewedSince(used string) bool {
	if t.id.Fingerprint() != used {
		return true
	}
	reloaded, err := t.id.Reload()
	return err == nil && reloaded
}

// certificateRefused reports whether resp is a 401 for an expired or revoked certificate. It leaves the body readable.
func certificateRefused(resp *http.Response) bool {
	if resp.StatusCode != http.StatusUnauthorized {
		return false
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	rest := io.Reader(resp.Body)
	if err != nil {
		rest = errReader{err}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), rest), resp.Body}
	reason := errorReason(head)
	return reason == ReasonCertificateExpired || reason == ReasonCertificateRevoked
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// errorReason is the "error" code of a JSON error body ("" when there is none).
func errorReason(body []byte) string {
	var shape struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &shape) != nil {
		return ""
	}
	return shape.Error
}
