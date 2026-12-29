package agent

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

// certificate is the one from the config, else a fresh one for this run;
// the server checks it against the token, not against who issued it.
func (a *Agent) certificate() (tls.Certificate, error) {
	if a.cfg.Cert != "" && a.cfg.Key != "" {
		return tls.LoadX509KeyPair(a.cfg.Cert, a.cfg.Key)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	t := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "repodepot-agent"},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

var nonceForm = regexp.MustCompile(`^[0-9a-f]{32,128}$`)

func (a *Agent) handleIdentity(w http.ResponseWriter, r *http.Request) {
	nonce := r.URL.Query().Get("nonce")
	if r.TLS == nil || a.fingerprint == "" || !nonceForm.MatchString(nonce) {
		writeJSON(w, 400, map[string]string{"message": "Ask over TLS, with a nonce."})
		return
	}
	writeJSON(w, 200, spec.Identity{Proof: spec.IdentityProof(a.cfg.Token, nonce, a.fingerprint)})
}

// Serve answers on l until it's closed: TLS, and plain HTTP for a server
// from before 0.7.1. A current server only ever uses TLS.
func (a *Agent) Serve(l net.Listener) error {
	cert, err := a.certificate()
	if err != nil {
		return err
	}
	a.fingerprint = spec.Fingerprint(cert.Certificate[0])
	return a.srv.Serve(newBothListener(l, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}))
}

// bothListener looks at each connection's first byte: 0x16 starts a TLS
// handshake. Looking happens off the accept loop, so a silent connection
// can't hold up others.
type bothListener struct {
	net.Listener
	cfg   *tls.Config
	conns chan net.Conn
	errs  chan error
	done  chan struct{}
	once  sync.Once
}

func newBothListener(l net.Listener, cfg *tls.Config) *bothListener {
	b := &bothListener{Listener: l, cfg: cfg, conns: make(chan net.Conn), errs: make(chan error, 1), done: make(chan struct{})}
	go b.accept()
	return b
}

func (b *bothListener) accept() {
	for {
		c, err := b.Listener.Accept()
		if err != nil {
			b.errs <- err
			return
		}
		go b.sort(c)
	}
}

func (b *bothListener) sort(c net.Conn) {
	p := &peeked{Conn: c, r: bufio.NewReader(c)}
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := p.r.Peek(1)
	c.SetReadDeadline(time.Time{})
	if err != nil {
		c.Close()
		return
	}
	var out net.Conn = p
	if first[0] == 0x16 {
		out = tls.Server(p, b.cfg)
	}
	select {
	case b.conns <- out:
	case <-b.done:
		c.Close()
	}
}

func (b *bothListener) Accept() (net.Conn, error) {
	select {
	case c := <-b.conns:
		return c, nil
	case err := <-b.errs:
		return nil, err
	case <-b.done:
		return nil, net.ErrClosed
	}
}

func (b *bothListener) Close() error {
	b.once.Do(func() { close(b.done) })
	return b.Listener.Close()
}

type peeked struct {
	net.Conn
	r *bufio.Reader
}

func (p *peeked) Read(b []byte) (int, error) { return p.r.Read(b) }
