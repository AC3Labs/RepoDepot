package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/AC3Labs/RepoDepot/internal/agent"
	"github.com/AC3Labs/RepoDepot/internal/spec"
)

func TestParseEnvExampleAndPorts(t *testing.T) {
	env := parseEnvExample("# The port to listen on\nPORT=8080\n\n# DB_HOST=unused\nexport DB_PASSWORD=\"change me\"\nTZ=UTC # zone\nPORT=1\n")
	if len(env) != 3 || env[0].Help != "The port to listen on" || env[0].Default != "8080" || env[1].Default != "change me" || !env[1].Secret || env[2].Default != "UTC" {
		t.Fatalf("%+v", env)
	}
	ports := parsePorts("ports:\n  - \"8080:80\"\n  - 127.0.0.1:9000:9000/tcp\n  - ${WEB:-3000}:3000\n  - '53:53/udp'\nvolumes:\n  - ./data:/data\n")
	want := []PortUse{{"", 8080}, {"", 9000}, {"WEB", 3000}}
	if fmt.Sprint(ports) != fmt.Sprint(want) {
		t.Fatalf("%+v", ports)
	}
}

// signedIn starts a server against the fake GitHub with one admin.
func signedIn(t *testing.T, gh *fakeGitHub) (*Server, *browser) {
	t.Helper()
	s, err := New(Config{DataDir: t.TempDir(), Listen: ":0", AgentsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.settings.Set("github_api", gh.srv.URL)
	s.settings.Set("cache_repo_minutes", "0")
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	b := &browser{t: t, base: srv.URL, c: &http.Client{Jar: jar}}
	resp, err := b.c.PostForm(srv.URL+"/setup", url.Values{"name": {"A"}, "email": {"a@example.com"}, "password": {"pass-word-1"}, "password_confirm": {"pass-word-1"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	b.page("/")
	return s, b
}

func TestMyGitHubNoticesWhatsNew(t *testing.T) {
	gh := newFakeGitHub(t)
	s, b := signedIn(t, gh)
	if code := b.call("POST", "/api/mine/check", nil, nil); code != 422 {
		t.Fatalf("unconfigured: %d", code)
	}
	s.settings.Set("github_token", "test-token")

	var data struct {
		Repos []MineRepo `json:"repos"`
		Error string     `json:"error"`
	}
	b.call("POST", "/api/mine/check", nil, &data)
	if data.Error != "" || len(data.Repos) != 1 {
		t.Fatalf("%+v", data)
	}
	r := data.Repos[0]
	if r.Build != "success" || r.Stars != 1234 || r.Release != "v1.0.0" || !r.Detailed || r.Views != 0 {
		t.Fatalf("%+v", r)
	}
	gh.mu.Lock()
	gh.extraStars, gh.pulls, gh.broken = 2, 1, true
	gh.mu.Unlock()
	// Answers are kept for a minute; forget them to look again.
	s.store.db.Exec(`DELETE FROM http_cache`)
	s.gh = newGitHub(s.settings, s.store)
	b.call("POST", "/api/mine/check", nil, &data)
	now := data.Repos[0]
	if got := strings.Join(mineNews(&r, &now), "; "); got != "2 new stars; 1 new pull request; a build failed (Tests)" {
		t.Fatalf("news: %q (%+v)", got, now)
	}
	if now.Issues != 0 || now.Pulls != 1 {
		t.Fatalf("issues and pulls: %+v", now)
	}
	if body := b.page("/mine"); !strings.Contains(body, "My GitHub") || !strings.Contains(body, "minePage(") {
		t.Fatal("the page didn't render")
	}
}

func TestSnapshotsRestoreAndControlsThroughTheServer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses tar and sh")
	}
	gh := newFakeGitHub(t)
	s, b := signedIn(t, gh)
	token := strings.Repeat("a", 32)
	ag := agent.New(&agent.Config{Token: token, AppsDir: filepath.Join(t.TempDir(), "apps")})
	agentSrv := httptest.NewServer(ag.Handler())
	defer agentSrv.Close()
	au, _ := url.Parse(agentSrv.URL)
	port, _ := strconv.Atoi(au.Port())
	var made struct{ Machine Machine }
	b.call("POST", "/api/machines", map[string]any{"name": "Box", "host": au.Hostname(), "port": port, "token": token}, &made)
	mid := made.Machine.ID
	b.call("GET", fmt.Sprintf("/api/machines/%d/status", mid), nil, nil)

	var res struct{ Results []installResult }
	b.call("POST", "/api/install", map[string]any{"repo": "me/tool", "machines": []int64{mid}, "method": "source", "track": "release", "options": AppOptions{ComposeProject: "sneaky"}}, &res)
	if len(res.Results) != 1 || res.Results[0].Error != "" {
		t.Fatalf("install: %+v", res)
	}
	id := res.Results[0].AppID
	app := func() *App { a, _ := s.store.App(id); return a }
	idle := func() {
		waitFor(t, "the job", func() bool { a := app(); return a.ActiveJob == 0 && a.Status != "updating" && a.Status != "installing" })
	}
	idle()
	if a := app(); a.Status != "installed" || a.Options.ComposeProject != "" {
		t.Fatalf("after install: %+v", a)
	}

	gh.mu.Lock()
	gh.releases = []string{"v1.1.0", "v1.0.0"}
	gh.mu.Unlock()
	b.call("POST", "/api/check", nil, nil)
	b.call("POST", fmt.Sprintf("/api/apps/%d/update", id), map[string]any{}, nil)
	idle()
	var snaps struct{ Snapshots []spec.Snapshot }
	if code := b.call("GET", fmt.Sprintf("/api/apps/%d/snapshots", id), nil, &snaps); code != 200 || len(snaps.Snapshots) != 1 || snaps.Snapshots[0].Ref != "v1.0.0" {
		t.Fatalf("snapshots %d: %+v", code, snaps)
	}
	if code := b.call("POST", fmt.Sprintf("/api/apps/%d/restore", id), map[string]any{"id": snaps.Snapshots[0].ID}, nil); code != 200 {
		t.Fatalf("restore: %d", code)
	}
	idle()
	if a := app(); a.InstalledRef != "v1.0.0" || a.SkippedRef != "v1.1.0" || a.Status != "installed" {
		t.Fatalf("after restore: ref %s skipped %s %s", a.InstalledRef, a.SkippedRef, a.Status)
	}

	s.checkApps(context.Background())
	if a := app(); a.RunState != spec.RunNone {
		t.Fatalf("run state %q", a.RunState)
	}
	var logs struct{ Text string }
	if code := b.call("GET", fmt.Sprintf("/api/apps/%d/logs", id), nil, &logs); code != 200 || !strings.Contains(logs.Text, "no log") {
		t.Fatalf("logs %d %q", code, logs.Text)
	}
	if code := b.call("POST", fmt.Sprintf("/api/apps/%d/control", id), map[string]any{"action": "restart"}, nil); code != 502 {
		t.Fatalf("restart of something that doesn't run: %d", code)
	}
	var busy struct{ Busy []int }
	if code := b.call("POST", fmt.Sprintf("/api/machines/%d/ports", mid), map[string]any{"ports": []int{port}}, &busy); code != 200 || len(busy.Busy) != 1 {
		t.Fatalf("ports %d %+v", code, busy)
	}

	// Adopting something already running: tracked, never touched.
	var adopted struct {
		AppID int64 `json:"app_id"`
	}
	body := map[string]any{"repo": "https://github.com/me/tool", "project": "mytool", "version": "1.0.0", "dir": "/srv/tool"}
	if code := b.call("POST", fmt.Sprintf("/api/machines/%d/adopt", mid), body, &adopted); code != 200 {
		t.Fatalf("adopt: %d", code)
	}
	a, _ := s.store.App(adopted.AppID)
	if a.Method != MethodTrack || a.InstalledRef != "v1.0.0" || a.Options.ComposeProject != "mytool" {
		t.Fatalf("adopted: %+v", a)
	}
	if code := b.call("POST", fmt.Sprintf("/api/machines/%d/adopt", mid), body, nil); code != 409 {
		t.Fatalf("adopting twice: %d", code)
	}
	for _, p := range []string{"/", fmt.Sprintf("/apps/%d", id), "/machines", "/settings?tab=github"} {
		if html := b.page(p); !strings.Contains(html, "My GitHub") {
			t.Fatalf("%s didn't render", p)
		}
	}
}
