package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

type Machine struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Token        string `json:"-"`
	UseTLS       bool   `json:"use_tls"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Hostname     string `json:"hostname"`
	AgentVersion string `json:"agent_version"`
	Docker       bool   `json:"docker"`
	Admin        bool   `json:"admin"`
	AppsDir      string `json:"apps_dir"`
	Status       string `json:"status"`
	LastSeen     string `json:"last_seen"`
	Features     string `json:"features"` // what the agent can do, comma separated
	CertPin      string `json:"-"`        // the agent's certificate, once it proved it has the token
	RequireTLS   bool   `json:"-"`        // never talk to it unencrypted
	Encrypted    bool   `json:"encrypted"`
}

// Can reports whether the machine's agent has a feature.
func (m *Machine) Can(feature string) bool {
	for _, f := range strings.Split(m.Features, ",") {
		if f == feature {
			return true
		}
	}
	return false
}

const machineCols = `id, name, host, port, token, use_tls, os, arch, hostname, agent_version, docker, admin, apps_dir, status, last_seen, features, cert_pin, require_tls`

func scanMachine(sc interface{ Scan(...any) error }) (*Machine, error) {
	m := &Machine{}
	err := sc.Scan(&m.ID, &m.Name, &m.Host, &m.Port, &m.Token, &m.UseTLS, &m.OS, &m.Arch, &m.Hostname, &m.AgentVersion, &m.Docker, &m.Admin, &m.AppsDir, &m.Status, &m.LastSeen, &m.Features, &m.CertPin, &m.RequireTLS)
	m.Encrypted = m.CertPin != ""
	return m, err
}

func (s *Store) Machines() ([]*Machine, error) {
	rows, err := s.db.Query(`SELECT ` + machineCols + ` FROM machines ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Machine
	for rows.Next() {
		m, err := scanMachine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Store) Machine(id int64) (*Machine, error) {
	return scanMachine(s.db.QueryRow(`SELECT `+machineCols+` FROM machines WHERE id = ?`, id))
}

// OSLabel is "Linux", "Windows" or "" when not known yet.
func (m *Machine) OSLabel() string {
	switch m.OS {
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	case "darwin":
		return "macOS"
	}
	return m.OS
}

// ---- agent client ----

type AgentClient struct {
	m     *Machine
	store *Store
	// Connecting waits connect; a whole request waits timeout (0: the
	// request's own context limits it).
	connect, timeout time.Duration
}

func (s *Server) agent(m *Machine) *AgentClient {
	return &AgentClient{m: m, store: s.store, connect: time.Duration(s.settings.Int("agent_timeout_seconds")) * time.Second, timeout: 20 * time.Second}
}

func (a *AgentClient) url(scheme, path string) string {
	return scheme + "://" + net.JoinHostPort(a.m.Host, strconv.Itoa(a.m.Port)) + path
}

var errWrongCert = errors.New("the agent's certificate changed")

// client accepts only the certificate pinned ("" = any: used to ask the
// agent to prove itself, and for agents from before 0.7.1 with their own).
func (a *AgentClient) client(pin string, timeout time.Duration) *http.Client {
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} // checked below, not by issuer
	if pin != "" {
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || spec.Fingerprint(cs.PeerCertificates[0].Raw) != pin {
				return errWrongCert
			}
			return nil
		}
	}
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		DialContext:       (&net.Dialer{Timeout: a.connect, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:   cfg,
		DisableKeepAlives: true,
	}}
}

var errPlain = errors.New("the agent doesn't answer over TLS")

// identify asks the agent to prove it holds the token, and returns the
// fingerprint of the certificate it proved.
func (a *AgentClient) identify(ctx context.Context) (string, error) {
	raw := make([]byte, 32)
	rand.Read(raw)
	nonce := hex.EncodeToString(raw)
	ctx, cancel := context.WithTimeout(ctx, a.connect+10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url("https", "/api/identity?nonce="+nonce), nil)
	if err != nil {
		return "", err
	}
	resp, err := a.client("", 0).Do(req)
	if err != nil {
		var notTLS tls.RecordHeaderError
		if errors.As(err, &notTLS) || strings.Contains(err.Error(), "server gave HTTP response to HTTPS client") {
			return "", errPlain
		}
		return "", err
	}
	defer resp.Body.Close()
	var id spec.Identity
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&id) != nil {
		return "", errPlain // an agent from before 0.7.1 serving its own certificate
	}
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		return "", errPlain
	}
	pin := spec.Fingerprint(resp.TLS.PeerCertificates[0].Raw)
	if !hmac.Equal([]byte(id.Proof), []byte(spec.IdentityProof(a.m.Token, nonce, pin))) {
		return "", fmt.Errorf("the agent on %s didn't prove it has this machine's token; check it matches the agent's config", a.m.Name)
	}
	return pin, nil
}

// send makes one request with the token, encrypted whenever the agent can.
// body is called again if the request has to be repeated.
func (a *AgentClient) send(ctx context.Context, method, path string, header http.Header, body func() (io.Reader, int64, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		scheme, pin := "https", a.m.CertPin
		if pin == "" {
			p, err := a.identify(ctx)
			switch {
			case err == nil:
				pin = p
				a.pinned(pin)
			case errors.Is(err, errPlain) && !a.m.RequireTLS:
				if !a.m.UseTLS {
					scheme = "http" // an agent from before 0.7.1, until it's updated
				}
			case errors.Is(err, errPlain):
				return nil, fmt.Errorf("the agent on %s only answers unencrypted, so nothing was sent; update it with the install command", a.m.Name)
			default:
				return nil, err
			}
		}
		var r io.Reader
		var size int64
		if body != nil {
			var err error
			if r, size, err = body(); err != nil {
				return nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, a.url(scheme, path), r)
		if err != nil {
			return nil, err
		}
		if size > 0 {
			req.ContentLength = size
		}
		for k, v := range header {
			req.Header[k] = v
		}
		req.Header.Set("Authorization", "Bearer "+a.m.Token)
		resp, err := a.client(pin, a.timeout).Do(req)
		// A restarted agent has a new certificate: have it prove itself again.
		if errors.Is(err, errWrongCert) && attempt == 0 {
			a.m.CertPin = ""
			continue
		}
		return resp, err
	}
}

// pinned remembers the certificate, and that this agent can do TLS.
func (a *AgentClient) pinned(pin string) {
	a.m.CertPin, a.m.RequireTLS, a.m.Encrypted = pin, true, true
	a.store.db.Exec(`UPDATE machines SET cert_pin = ?, require_tls = 1 WHERE id = ?`, pin, a.m.ID)
}

func (a *AgentClient) do(ctx context.Context, method, path string, body any, out any) error {
	var payload func() (io.Reader, int64, error)
	if body != nil {
		raw, _ := json.Marshal(body)
		payload = func() (io.Reader, int64, error) { return bytes.NewReader(raw), int64(len(raw)), nil }
	}
	resp, err := a.send(ctx, method, path, http.Header{"Content-Type": {"application/json"}}, payload)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) {
			return fmt.Errorf("couldn't reach %s: %s", a.m.Name, shortErr(err))
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		if e.Message == "" {
			e.Message = resp.Status
		}
		if resp.StatusCode == 401 {
			e.Message = "the agent on " + a.m.Name + " rejected the token; check it matches the agent's config"
		}
		return fmt.Errorf("%s", e.Message)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func shortErr(err error) string {
	if err == nil {
		return ""
	}
	if e, ok := err.(net.Error); ok && e.Timeout() {
		return "no answer (asleep, off, or a firewall)"
	}
	s := err.Error()
	if strings.Contains(s, "Client.Timeout") || strings.Contains(s, "i/o timeout") {
		return "no answer (asleep, off, or a firewall)"
	}
	if strings.Contains(s, "connection refused") {
		return "connection refused (is the agent running?)"
	}
	if i := strings.LastIndex(s, ": "); i >= 0 {
		return s[i+2:]
	}
	return s
}

func (a *AgentClient) Health(ctx context.Context) (*spec.Health, error) {
	h := &spec.Health{}
	return h, a.do(ctx, http.MethodGet, "/api/health", nil, h)
}

func (a *AgentClient) StartJob(ctx context.Context, j *spec.Job) (*spec.JobState, error) {
	st := &spec.JobState{}
	return st, a.do(ctx, http.MethodPost, "/api/jobs", j, st)
}

func (a *AgentClient) Job(ctx context.Context, id string) (*spec.JobState, error) {
	st := &spec.JobState{}
	return st, a.do(ctx, http.MethodGet, "/api/jobs/"+id, nil, st)
}

// refreshMachine asks the agent how it is and records the answer.
func (s *Server) refreshMachine(ctx context.Context, m *Machine) {
	h, err := s.agent(m).Health(ctx)
	was := m.Status
	if err != nil {
		m.Status = "offline"
		s.store.db.Exec(`UPDATE machines SET status = 'offline' WHERE id = ?`, m.ID)
	} else {
		m.Status, m.OS, m.Arch, m.Hostname, m.AgentVersion, m.Docker, m.Admin, m.AppsDir = "online", h.OS, h.Arch, h.Hostname, h.Version, h.Docker, h.Admin, h.AppsDir
		m.LastSeen = nowDB()
		m.Features = strings.Join(h.Features, ",")
		s.store.db.Exec(`UPDATE machines SET features = ? WHERE id = ?`, m.Features, m.ID)
		s.store.db.Exec(`UPDATE machines SET status = 'online', os = ?, arch = ?, hostname = ?, agent_version = ?, docker = ?, admin = ?, apps_dir = ?, last_seen = ? WHERE id = ?`,
			h.OS, h.Arch, h.Hostname, h.Version, h.Docker, h.Admin, h.AppsDir, m.LastSeen, m.ID)
	}
	if was != "" && was != "unknown" && was != m.Status && s.settings.Bool("notify_machines") {
		if m.Status == "online" {
			s.notify(fmt.Sprintf("%s is back online", m.Name), "The agent answered again.", "white_check_mark", "/machines", nil)
		} else {
			s.notify(fmt.Sprintf("%s went offline", m.Name), "Its agent stopped answering: "+shortErr(err), "warning", "/machines", nil)
		}
	}
}
