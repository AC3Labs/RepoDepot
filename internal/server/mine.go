package server

// The owner's own GitHub repos: what's new on each since the last look.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type mineState struct {
	running atomic.Bool
	lastRun atomic.Int64
	mu      sync.Mutex
	err     string
}

// MineRepo is one of the owner's repos as last seen.
type MineRepo struct {
	Full        string `json:"full_name"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Private     bool   `json:"private"`
	Pushed      string `json:"pushed_at"`
	Stars       int    `json:"stars"`
	Forks       int    `json:"forks"`
	Issues      int    `json:"issues"`
	Pulls       int    `json:"pulls"`
	Release     string `json:"release"`
	Downloads   int    `json:"downloads"` // all files of the last 100 releases
	Build       string `json:"build"`     // success, failure, running or ""
	BuildName   string `json:"build_name"`
	BuildURL    string `json:"build_url"`
	BuildID     int64  `json:"build_id"`
	Views       int    `json:"views"`  // last 14 days
	Clones      int    `json:"clones"` // last 14 days
	Detailed    bool   `json:"detailed"`
}

func (s *Server) mineConfigured() bool {
	return s.settings.Bool("mine_enabled") && (s.settings.Get("github_token") != "" || strings.TrimSpace(s.settings.Get("github_user")) != "")
}

func (s *Server) mineDue() bool {
	return s.mineConfigured() && time.Since(time.Unix(s.mine.lastRun.Load(), 0)) >= time.Duration(s.settings.Int("mine_minutes"))*time.Minute
}

func (s *Server) mineList(ctx context.Context) ([]Repo, bool, error) {
	user := strings.TrimSpace(s.settings.Get("github_user"))
	own := false
	if s.settings.Get("github_token") != "" {
		var me struct{ Login string }
		if err := s.gh.getJSON(ctx, "/user", time.Minute, &me); err != nil {
			return nil, false, err
		}
		if user == "" || strings.EqualFold(user, me.Login) {
			user, own = me.Login, true
		}
	}
	p := "/users/" + url.PathEscape(user) + "/repos?per_page=100&sort=pushed"
	if own {
		p = "/user/repos?affiliation=owner&per_page=100&sort=pushed"
	}
	var all []Repo
	if err := s.gh.getJSON(ctx, p, time.Minute, &all); err != nil {
		return nil, false, err
	}
	var out []Repo
	for _, r := range all {
		if !r.Fork && !r.Archived && len(out) < s.settings.Int("mine_repos") {
			out = append(out, r)
		}
	}
	return out, s.settings.Get("github_token") != "", nil
}

// mineRepo fills in one repo. A detail GitHub won't give (no permission,
// say) keeps what was seen before.
func (s *Server) mineRepo(ctx context.Context, r Repo, detailed bool, old *MineRepo) *MineRepo {
	m := &MineRepo{}
	if old != nil {
		*m = *old
	}
	m.Full, m.Name, m.URL, m.Description, m.Private, m.Pushed = r.FullName, r.Name, r.HTMLURL, r.Description, r.Private, r.PushedAt
	m.Stars, m.Forks, m.Detailed = r.Stars, r.Forks, detailed
	m.Issues = r.OpenIssues // includes pull requests until they're counted below
	if !detailed {
		return m
	}
	base := "/repos/" + r.FullName
	var pulls []struct{ Number int }
	if s.gh.getJSON(ctx, base+"/pulls?state=open&per_page=100", time.Minute, &pulls) == nil {
		m.Pulls = len(pulls)
	}
	if m.Issues -= m.Pulls; m.Issues < 0 {
		m.Issues = 0
	}
	var rels []Release
	if s.gh.getJSON(ctx, base+"/releases?per_page=100", time.Minute, &rels) == nil {
		m.Release, m.Downloads = "", 0
		for _, rel := range rels {
			if m.Release == "" && !rel.Draft {
				m.Release = rel.TagName
			}
			for _, a := range rel.Assets {
				m.Downloads += a.DownloadCount
			}
		}
	}
	var runs struct {
		Runs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			URL        string `json:"html_url"`
		} `json:"workflow_runs"`
	}
	if s.gh.getJSON(ctx, base+"/actions/runs?per_page=1&branch="+url.QueryEscape(r.DefaultBranch), time.Minute, &runs) == nil && len(runs.Runs) > 0 {
		run := runs.Runs[0]
		m.BuildName, m.BuildURL, m.BuildID = run.Name, run.URL, run.ID
		switch {
		case run.Status != "completed":
			m.Build = "running"
		case run.Conclusion == "success" || run.Conclusion == "skipped" || run.Conclusion == "neutral":
			m.Build = "success"
		default:
			m.Build = "failure"
		}
	}
	// Traffic needs push access; without it the numbers stay at zero.
	var traffic struct{ Count int }
	if s.gh.getJSON(ctx, base+"/traffic/views", time.Hour, &traffic) == nil {
		m.Views = traffic.Count
	}
	traffic.Count = 0
	if s.gh.getJSON(ctx, base+"/traffic/clones", time.Hour, &traffic) == nil {
		m.Clones = traffic.Count
	}
	return m
}

// mineNews says what changed between two looks at a repo.
func mineNews(old, now *MineRepo) []string {
	var out []string
	gained := func(a, b int, one, many string) {
		if d := b - a; d == 1 {
			out = append(out, "1 new "+one)
		} else if d > 1 {
			out = append(out, fmt.Sprintf("%d new %s", d, many))
		}
	}
	gained(old.Stars, now.Stars, "star", "stars")
	gained(old.Forks, now.Forks, "fork", "forks")
	if old.Detailed == now.Detailed {
		gained(old.Issues, now.Issues, "issue", "issues")
		gained(old.Pulls, now.Pulls, "pull request", "pull requests")
		if now.Build == "failure" && old.BuildID != now.BuildID {
			out = append(out, "a build failed ("+now.BuildName+")")
		}
	}
	return out
}

func (s *Server) savedMine() map[string]*MineRepo {
	out := map[string]*MineRepo{}
	rows, err := s.store.db.Query(`SELECT data FROM mine_repos`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		m := &MineRepo{}
		if rows.Scan(&raw) == nil && json.Unmarshal([]byte(raw), m) == nil {
			out[m.Full] = m
		}
	}
	return out
}

func (s *Server) checkMine(ctx context.Context) {
	if !s.mineConfigured() || !s.mine.running.CompareAndSwap(false, true) {
		return
	}
	defer s.mine.running.Store(false)
	s.mine.lastRun.Store(time.Now().Unix())
	setErr := func(e string) { s.mine.mu.Lock(); s.mine.err = e; s.mine.mu.Unlock() }
	repos, detailed, err := s.mineList(ctx)
	if err != nil {
		setErr(err.Error())
		return
	}
	setErr("")
	saved := s.savedMine()
	out := make([]*MineRepo, len(repos))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, r := range repos {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			out[i] = s.mineRepo(ctx, r, detailed, saved[r.FullName])
		}()
	}
	wg.Wait()
	keep := map[string]bool{}
	for _, m := range out {
		keep[m.Full] = true
		raw, _ := json.Marshal(m)
		s.store.db.Exec(`INSERT INTO mine_repos (full_name, data, checked_at) VALUES (?, ?, ?)
			ON CONFLICT(full_name) DO UPDATE SET data = excluded.data, checked_at = excluded.checked_at`, m.Full, string(raw), nowDB())
		if old := saved[m.Full]; old != nil && s.settings.Bool("notify_mine") {
			if news := mineNews(old, m); len(news) > 0 {
				s.notify(m.Name+" on GitHub", strings.Join(news, ", "), "star", "/mine", nil)
			}
		}
	}
	for full := range saved {
		if !keep[full] {
			s.store.db.Exec(`DELETE FROM mine_repos WHERE full_name = ?`, full)
		}
	}
}

func (s *Server) mineData() map[string]any {
	list := []*MineRepo{}
	for _, m := range s.savedMine() {
		list = append(list, m)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Pushed > list[j].Pushed })
	s.mine.mu.Lock()
	msg := s.mine.err
	s.mine.mu.Unlock()
	return map[string]any{"repos": list, "error": msg, "configured": s.mineConfigured(), "checking": s.mine.running.Load(), "last_check": s.mine.lastRun.Load()}
}

func (s *Server) pageMine(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, 200, "mine", "My GitHub", "mine", map[string]any{"Mine": s.mineData()})
}

func (s *Server) apiMine(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.mineData())
}

func (s *Server) apiMineCheck(w http.ResponseWriter, r *http.Request) {
	if !s.mineConfigured() {
		jsonError(w, 422, "Add your GitHub username or a token in Settings → GitHub first.")
		return
	}
	s.checkMine(r.Context())
	writeJSON(w, 200, s.mineData())
}
