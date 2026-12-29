package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/AC3Labs/RepoDepot/internal/agent"
	"github.com/AC3Labs/RepoDepot/internal/spec"
)

// join invites someone with a role and signs them in.
func join(t *testing.T, s *Server, admin *browser, role string) *browser {
	t.Helper()
	var inv struct{ Link string }
	admin.call("POST", "/api/users/invite", map[string]string{"email": role + "@example.com", "role": role}, &inv)
	m := inviteLink.FindStringSubmatch(inv.Link)
	b := newBrowser(t, admin.base)
	b.form("/invite/"+m[2], url.Values{"name": {role}, "password": {"pass-word-1"}, "password_confirm": {"pass-word-1"}})
	return b
}

func addMachine(t *testing.T, b *browser, u *url.URL, token string) int64 {
	t.Helper()
	port, _ := strconv.Atoi(u.Port())
	var made struct{ Machine Machine }
	b.call("POST", "/api/machines", map[string]any{"name": "Box", "host": u.Hostname(), "port": port, "token": token}, &made)
	b.call("GET", fmt.Sprintf("/api/machines/%d/status", made.Machine.ID), nil, nil)
	return made.Machine.ID
}

func TestMembersCannotGetRootOrPickFolders(t *testing.T) {
	gh := newFakeGitHub(t)
	s, admin := signedIn(t, gh)
	token := strings.Repeat("a", 32)
	mid := addMachine(t, admin, serveAgent(t, agent.New(&agent.Config{Token: token, AppsDir: t.TempDir()})), token)
	member := join(t, s, admin, RoleMember)
	try := func(opts AppOptions, dirs map[string]string) (int, []installResult) {
		var res struct{ Results []installResult }
		code := member.call("POST", "/api/install", map[string]any{"repo": "me/tool", "machines": []int64{mid}, "method": "source", "track": "release", "options": opts, "dirs": dirs}, &res)
		return code, res.Results
	}
	for name, o := range map[string]AppOptions{
		"own compose file":  {GeneratedCompose: "services:\n  x:\n    privileged: true\n"},
		"service program":   {Service: true, ServiceExec: "/bin/sh"},
		"service arguments": {Service: true, ServiceArgs: "-c id"},
	} {
		if code, _ := try(o, nil); code != 403 {
			t.Errorf("%s: a member got %d", name, code)
		}
	}
	if code, _ := try(AppOptions{Service: true, ServiceArgs: "a\nExecStartPre=/bin/true"}, nil); code != 422 {
		t.Errorf("two lines of arguments: %d", code)
	}
	if code, _ := try(AppOptions{OpenURL: "javascript:alert(1)"}, nil); code != 422 {
		t.Errorf("javascript address: %d", code)
	}
	if _, res := try(AppOptions{}, map[string]string{fmt.Sprint(mid): "/home/docker/apps"}); len(res) != 1 || !strings.Contains(res[0].Error, "Only an admin") {
		t.Errorf("own folder: %+v", res)
	}
	if apps, _ := s.store.Apps(); len(apps) != 0 {
		t.Fatalf("something was installed: %d", len(apps))
	}
}

func TestViewersSeeNoSecretsOrPrivateRepos(t *testing.T) {
	gh := newFakeGitHub(t)
	s, admin := signedIn(t, gh)
	token := strings.Repeat("a", 32)
	mid := addMachine(t, admin, serveAgent(t, agent.New(&agent.Config{Token: token, AppsDir: t.TempDir()})), token)
	admin.call("POST", "/api/install", map[string]any{"repo": "me/tool", "machines": []int64{mid}, "method": "track", "track": "release", "version": "v1.0.0",
		"options": AppOptions{Env: "PASSWORD=hunter2", UpdateCommand: "echo hunter3"}}, nil)
	viewer := join(t, s, admin, RoleViewer)
	for _, p := range []string{"/", "/api/apps", "/apps/1"} {
		if body := viewer.page(p); strings.Contains(body, "hunter") {
			t.Errorf("%s shows a secret", p)
		}
		if body := admin.page(p); !strings.Contains(body, "hunter2") {
			t.Errorf("%s: the admin lost the settings", p)
		}
	}
	gh.mu.Lock()
	gh.private = true
	gh.mu.Unlock()
	s.store.db.Exec(`DELETE FROM http_cache`)
	s.gh = newGitHub(s.settings, s.store)
	for _, p := range []string{"/api/repo/me/tool/inspect", "/api/repo/me/tool/readme", "/api/repo/me/tool/file?path=main.go", "/api/apps/1/changes", "/api/apps/1/versions"} {
		if code := viewer.call("GET", p, nil, nil); code != 404 {
			t.Errorf("viewer %s: %d", p, code)
		}
		if code := admin.call("GET", p, nil, nil); code == 404 && !strings.Contains(p, "file") {
			t.Errorf("admin %s: %d", p, code)
		}
	}
	if body := viewer.page("/api/search?q=tool"); strings.Contains(body, "me/tool") {
		t.Errorf("search shows the private repo: %s", body)
	}
	// Links a repo supplies are web addresses or nothing.
	if r, _ := s.gh.Repo(context.Background(), "me/tool", 0); r.Homepage != "" {
		t.Errorf("homepage %q", r.Homepage)
	}
}

func TestForgedHostAndLockout(t *testing.T) {
	s, srv, admin := testServer(t)
	mail := newFakeSMTP(t)
	for k, v := range map[string]string{"smtp_host": "127.0.0.1", "smtp_port": mail.port(), "smtp_security": "none", "smtp_from": "d@example.com", "public_url": ""} {
		s.settings.Set(k, v)
	}
	admin.page("/")
	req, _ := http.NewRequest("POST", srv.URL+"/forgot", strings.NewReader("email=admin%40example.com"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Host = "evil.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	waitFor(t, "the reset email", func() bool { return mail.count() == 1 })
	if msg := mail.last(); strings.Contains(msg, "evil.example") || !strings.Contains(msg, srv.URL+"/reset/") {
		t.Fatalf("reset link:\n%s", msg)
	}

	// Another website can't post the sign-in form.
	req, _ = http.NewRequest("POST", srv.URL+"/login", strings.NewReader("email=a&password=b"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || resp.Header.Get("Content-Security-Policy") == "" {
		t.Fatalf("cross-site sign-in: %d %v", resp.StatusCode, resp.Header)
	}

	// Guessing at one account doesn't lock out another.
	s.settings.Set("login_attempts", "3")
	guess := newBrowser(t, srv.URL)
	for range 4 {
		guess.form("/login", url.Values{"email": {"nobody@example.com"}, "password": {"wrong-pass"}})
	}
	if code, body := newBrowser(t, srv.URL).form("/login", url.Values{"email": {"admin@example.com"}, "password": {"pass-word-1"}}); code != 200 || !strings.Contains(body, "My Depot") {
		t.Fatalf("the admin was locked out: %d", code)
	}

	// Only a named proxy is believed about who is calling.
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "172.18.0.5:4000"
	r.Header.Set("X-Forwarded-For", "6.6.6.6, 203.0.113.9")
	if got := s.clientIP(r); got != "172.18.0.5" {
		t.Errorf("no proxy set: %s", got)
	}
	s.settings.Set("trusted_proxies", "172.18.0.0/16")
	if got := s.clientIP(r); got != "203.0.113.9" {
		t.Errorf("behind the proxy: %s", got)
	}
}

func TestOneJobPerApp(t *testing.T) {
	gh := newFakeGitHub(t)
	s, b := signedIn(t, gh)
	b.call("POST", "/api/machines", map[string]any{"name": "Box", "host": "192.0.2.1", "port": 8471}, nil)
	res, err := s.store.db.Exec(`INSERT INTO apps (repo, slug, machine_id, method, track, dir, status, created_at, updated_at) VALUES ('me/tool','tool',1,'source','release','/x/y/z','installed','','')`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.addJob(id, "me/tool", &Machine{ID: 1}, "update", "v2", "v2", "t", "updating"); err == nil {
				mu.Lock()
				started++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if started != 1 {
		t.Fatalf("%d jobs started", started)
	}
}

// recorder counts what reaches an agent with the token on it, unencrypted.
func TestTheTokenOnlyTravelsEncrypted(t *testing.T) {
	gh := newFakeGitHub(t)
	s, b := signedIn(t, gh)
	token := strings.Repeat("a", 32)

	// A real agent: it proves itself, and is pinned.
	real := serveAgent(t, agent.New(&agent.Config{Token: token, AppsDir: t.TempDir()}))
	mid := addMachine(t, b, real, token)
	m, _ := s.store.Machine(mid)
	if m.Status != "online" || m.CertPin == "" || !m.RequireTLS {
		t.Fatalf("real agent: %+v", m)
	}
	// It restarts with a new certificate and proves itself again.
	s.store.db.Exec(`UPDATE machines SET cert_pin = ? WHERE id = ?`, strings.Repeat("0", 64), mid)
	b.call("GET", fmt.Sprintf("/api/machines/%d/status", mid), nil, nil)
	if again, _ := s.store.Machine(mid); again.Status != "online" || again.CertPin != m.CertPin {
		t.Fatalf("after a new certificate: %+v", again)
	}

	var sent sync.Map
	spy := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sent.Store(r.TLS != nil, true)
		}
		if r.URL.Path == "/api/identity" {
			json.NewEncoder(w).Encode(spec.Identity{Proof: strings.Repeat("0", 64)})
			return
		}
		json.NewEncoder(w).Encode(spec.Health{Version: "0.7.0.0"})
	}
	nothingSent := func(what string) {
		sent.Range(func(k, _ any) bool { t.Errorf("%s: the token was sent (tls %v)", what, k); sent.Delete(k); return true })
	}
	point := func(u string) *Machine {
		p, _ := url.Parse(u)
		host, port, _ := net.SplitHostPort(p.Host)
		s.store.db.Exec(`UPDATE machines SET host = ?, port = ? WHERE id = ?`, host, port, mid)
		m, _ := s.store.Machine(mid)
		s.refreshMachine(context.Background(), m)
		return m
	}
	// Someone in the middle, with a certificate but no token.
	impostor := httptest.NewTLSServer(http.HandlerFunc(spy))
	defer impostor.Close()
	if m := point(impostor.URL); m.Status != "offline" {
		t.Error("the impostor was accepted")
	}
	nothingSent("impostor")
	// Someone pretending the agent only speaks plain HTTP.
	plain := httptest.NewServer(http.HandlerFunc(spy))
	defer plain.Close()
	s.store.db.Exec(`UPDATE machines SET cert_pin = '' WHERE id = ?`, mid)
	if m := point(plain.URL); m.Status != "offline" {
		t.Error("plain HTTP was accepted")
	}
	nothingSent("downgrade")
	// A machine from before 0.7.1 still works until its agent is updated.
	s.store.db.Exec(`UPDATE machines SET require_tls = 0 WHERE id = ?`, mid)
	if m := point(plain.URL); m.Status != "online" || m.Encrypted {
		t.Errorf("old agent: %+v", m)
	}
	if m := point(real.String()); m.Status != "online" || !m.Encrypted || !m.RequireTLS {
		t.Errorf("updated agent: %+v", m)
	}
}

func TestLinkingAnAppAddedByHand(t *testing.T) {
	gh := newFakeGitHub(t)
	s, b := signedIn(t, gh)
	b.call("POST", "/api/machines", map[string]any{"name": "Box", "host": "192.0.2.1", "port": 8471}, nil)
	s.store.db.Exec(`UPDATE machines SET features = 'manage'`)
	b.call("POST", "/api/install", map[string]any{"repo": "me/tool", "machines": []int64{1}, "method": "track", "track": "release", "version": "v0.9.0",
		"options": AppOptions{OpenURL: "http://box:8080"}}, nil)
	var out struct {
		AppID int64 `json:"app_id"`
	}
	if code := b.call("POST", "/api/machines/1/adopt", map[string]any{"repo": "me/tool", "version": "v1.0.0", "project": "tool", "dir": "/srv/apps/tool"}, &out); code != 200 {
		t.Fatalf("link: %d", code)
	}
	apps, _ := s.store.Apps()
	if len(apps) != 1 || apps[0].ID != out.AppID || apps[0].Options.ComposeProject != "tool" || apps[0].Options.OpenURL != "http://box:8080" ||
		apps[0].InstalledRef != "v1.0.0" || apps[0].Dir != "/srv/apps/tool" {
		t.Fatalf("%d apps: %+v", len(apps), apps[0])
	}
}
