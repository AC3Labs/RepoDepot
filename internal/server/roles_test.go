package server

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/AC3Labs/RepoDepot/internal/agent"
)

// Members install and update apps, but only admins can set the commands the
// agent runs as root: post-install, a tracked app's update command and the
// compose override (security fix 0.6.2.0).
func TestOnlyAdminsSetCommands(t *testing.T) {
	gh := newFakeGitHub(t)
	gh.mu.Lock()
	gh.releases = []string{"v1.1.0", "v1.0.0"}
	gh.mu.Unlock()
	token := strings.Repeat("c", 32)
	ag := agent.New(&agent.Config{Token: token, AppsDir: t.TempDir()})
	agentSrv := httptest.NewServer(ag.Handler())
	defer agentSrv.Close()
	au, _ := url.Parse(agentSrv.URL)
	port, _ := strconv.Atoi(au.Port())

	s, err := New(Config{DataDir: t.TempDir(), Listen: ":0", AgentsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.settings.Set("github_api", gh.srv.URL)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	admin := &browser{t: t, base: srv.URL, c: &http.Client{Jar: jar}}
	resp, _ := admin.c.PostForm(srv.URL+"/setup", url.Values{"name": {"A"}, "email": {"a@example.com"}, "password": {"pass-word-1"}, "password_confirm": {"pass-word-1"}})
	resp.Body.Close()
	admin.page("/")
	var made struct{ Machine Machine }
	admin.call("POST", "/api/machines", map[string]any{"name": "Box", "host": au.Hostname(), "port": port, "token": token}, &made)
	admin.call("GET", fmt.Sprintf("/api/machines/%d/status", made.Machine.ID), nil, nil)

	if _, err := s.store.db.Exec(`INSERT INTO users (name, email, password, role, invited_by, created_at) VALUES ('M', 'm@example.com', ?, 'member', 'A', ?)`, hashPassword("pass-word-2"), nowDB()); err != nil {
		t.Fatal(err)
	}
	mjar, _ := cookiejar.New(nil)
	member := &browser{t: t, base: srv.URL, c: &http.Client{Jar: mjar}}
	resp, _ = member.c.PostForm(srv.URL+"/login", url.Values{"email": {"m@example.com"}, "password": {"pass-word-2"}})
	resp.Body.Close()
	member.page("/")

	mid := made.Machine.ID
	dir := t.TempDir()
	install := func(b *browser, opts map[string]any) (int, []installResult) {
		var res struct{ Results []installResult }
		code := b.call("POST", "/api/install", map[string]any{"repo": "me/tool", "machines": []int64{mid}, "method": "track", "track": "release",
			"version": "v1.0.0", "dirs": map[string]string{fmt.Sprint(mid): dir}, "options": opts}, &res)
		return code, res.Results
	}

	for _, field := range []string{"post_install", "update_command", "compose_override"} {
		if code, _ := install(member, map[string]any{field: "touch /tmp/pwned"}); code != 403 {
			t.Fatalf("member install with %s: got %d, want 403", field, code)
		}
	}
	code, res := install(member, nil)
	if code != 200 || len(res) != 1 || res[0].AppID == 0 {
		t.Fatalf("member install without commands: %d %+v", code, res)
	}
	id := res[0].AppID
	settings := func(b *browser, opts map[string]any) int {
		return b.call("POST", fmt.Sprintf("/api/apps/%d/settings", id), map[string]any{"track": "release", "location": dir, "options": opts}, nil)
	}
	if code := settings(member, map[string]any{"update_command": "id > /tmp/x"}); code != 403 {
		t.Fatalf("member sets update command: got %d, want 403", code)
	}
	if code := settings(member, map[string]any{"open_url": "https://example.com"}); code != 200 {
		t.Fatalf("member changes a harmless setting: got %d", code)
	}
	if code := settings(admin, map[string]any{"update_command": "echo ok", "open_url": "https://example.com"}); code != 200 {
		t.Fatalf("admin sets update command: got %d", code)
	}
	// The member can still save the app's settings as they are (keeping the admin's command)...
	if code := settings(member, map[string]any{"update_command": "echo ok", "open_url": "https://example.org"}); code != 200 {
		t.Fatalf("member saves settings keeping the admin's command: got %d", code)
	}
	// ...but not change or remove it.
	if code := settings(member, map[string]any{"update_command": "echo changed"}); code != 403 {
		t.Fatalf("member changes the admin's command: got %d, want 403", code)
	}
	if a, _ := s.store.App(id); a.Options.UpdateCommand != "echo ok" {
		t.Fatalf("update command is %q, want the admin's", a.Options.UpdateCommand)
	}
}
