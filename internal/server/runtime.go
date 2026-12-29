package server

// Apps after they're installed: whether they're running, controls, logs,
// snapshots, and adopting what's already on a machine.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

const needsManage = "The agent on this machine needs updating first (Machines → Update agent)."

func appRef(a *App) spec.AppRef {
	return spec.AppRef{App: a.Slug, Dir: a.Dir, Project: a.Options.ComposeProject, Container: a.Options.Container}
}

// watchable: there is something on the machine to ask about.
func watchable(a *App) bool {
	return a.Method != MethodTrack || a.Options.ComposeProject != "" || a.Options.Container != ""
}

// checkApps asks each machine how its apps are, and says so when one that
// was running stops.
func (s *Server) checkApps(ctx context.Context) {
	machines, _ := s.store.Machines()
	apps, _ := s.store.Apps()
	var wg sync.WaitGroup
	for _, m := range machines {
		if m.Status != "online" || !m.Can("manage") {
			continue
		}
		mine := map[string]*App{}
		refs := []spec.AppRef{}
		for _, a := range apps {
			if a.MachineID == m.ID && watchable(a) && a.ActiveJob == 0 && a.Status == "installed" {
				mine[a.Slug] = a
				refs = append(refs, appRef(a))
			}
		}
		if len(refs) == 0 {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			var res struct{ Apps []spec.AppStatus }
			if s.agent(m).do(c, http.MethodPost, "/api/status", map[string]any{"apps": refs}, &res) != nil {
				return
			}
			for _, st := range res.Apps {
				a := mine[st.App]
				if a == nil || st.State == "" {
					continue
				}
				s.store.db.Exec(`UPDATE apps SET run_state = ?, run_detail = ? WHERE id = ?`, st.State, st.Detail, a.ID)
				was := a.RunState == spec.RunRunning || a.RunState == spec.RunStarting
				down := st.State == spec.RunFailing || st.State == spec.RunStopped
				if was && down && a.Notify && s.settings.Bool("notify_app_down") {
					detail := st.Detail
					if detail == "" {
						detail = "It's no longer running."
					}
					s.notify(a.Name()+" stopped on "+a.MachineName, detail, "warning", fmt.Sprintf("/apps/%d", a.ID), nil)
				}
			}
		}()
	}
	wg.Wait()
}

// managed loads an app and its machine, checking the agent can do this.
func (s *Server) managed(w http.ResponseWriter, r *http.Request) (*App, *Machine) {
	a := s.appFromPath(w, r)
	if a == nil {
		return nil, nil
	}
	m, err := s.store.Machine(a.MachineID)
	if err != nil {
		jsonError(w, 404, "The machine for this app no longer exists.")
		return nil, nil
	}
	if !m.Can("manage") {
		jsonError(w, 409, needsManage)
		return nil, nil
	}
	if !watchable(a) {
		jsonError(w, 409, "This app is tracked by version only, so there's nothing to manage.")
		return nil, nil
	}
	return a, m
}

// slowAgent is the agent with time for a restart or a scan.
func (s *Server) slowAgent(m *Machine) *AgentClient {
	c := s.agent(m)
	c.timeout = 150 * time.Second
	return c
}

func (s *Server) apiControl(w http.ResponseWriter, r *http.Request) {
	var body struct{ Action string }
	if decodeJSON(r, &body) != nil {
		jsonError(w, 400, "Invalid request.")
		return
	}
	past := map[string]string{"start": "Started", "stop": "Stopped", "restart": "Restarted"}[body.Action]
	if past == "" {
		jsonError(w, 400, "Unknown action.")
		return
	}
	a, m := s.managed(w, r)
	if a == nil {
		return
	}
	if a.ActiveJob != 0 {
		jsonError(w, 409, "Wait for the running job to finish first.")
		return
	}
	var st spec.AppStatus
	if err := s.slowAgent(m).do(r.Context(), http.MethodPost, "/api/control", spec.ControlRequest{AppRef: appRef(a), Action: body.Action}, &st); err != nil {
		jsonError(w, 502, err.Error())
		return
	}
	// Recorded now, so stopping something on purpose isn't reported as a crash.
	s.store.db.Exec(`UPDATE apps SET run_state = ?, run_detail = ? WHERE id = ?`, st.State, st.Detail, a.ID)
	s.event(r, past+" an app", a.Repo+" on "+a.MachineName)
	writeJSON(w, 200, st)
}

func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	a, m := s.managed(w, r)
	if a == nil {
		return
	}
	lines, _ := strconv.Atoi(r.URL.Query().Get("lines"))
	var res struct {
		Text string `json:"text"`
	}
	if err := s.slowAgent(m).do(r.Context(), http.MethodPost, "/api/logs", spec.LogsRequest{AppRef: appRef(a), Lines: lines}, &res); err != nil {
		jsonError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

func (s *Server) snapshotsOf(ctx context.Context, m *Machine, a *App) ([]spec.Snapshot, error) {
	var res struct{ Snapshots []spec.Snapshot }
	err := s.agent(m).do(ctx, http.MethodGet, "/api/snapshots?app="+url.QueryEscape(a.Slug), nil, &res)
	if res.Snapshots == nil {
		res.Snapshots = []spec.Snapshot{}
	}
	return res.Snapshots, err
}

func (s *Server) apiSnapshots(w http.ResponseWriter, r *http.Request) {
	a, m := s.managed(w, r)
	if a == nil {
		return
	}
	list, err := s.snapshotsOf(r.Context(), m, a)
	if err != nil {
		jsonError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"snapshots": list})
}

func (s *Server) apiRestore(w http.ResponseWriter, r *http.Request) {
	var body struct{ ID string }
	if decodeJSON(r, &body) != nil || body.ID == "" {
		jsonError(w, 400, "Invalid request.")
		return
	}
	a, m := s.managed(w, r)
	if a == nil {
		return
	}
	if a.ActiveJob != 0 {
		jsonError(w, 409, "Wait for the running job to finish first.")
		return
	}
	list, err := s.snapshotsOf(r.Context(), m, a)
	if err != nil {
		jsonError(w, 502, err.Error())
		return
	}
	var snap *spec.Snapshot
	for i := range list {
		if list[i].ID == body.ID {
			snap = &list[i]
		}
	}
	if snap == nil {
		jsonError(w, 404, "That snapshot isn't on the machine any more.")
		return
	}
	label := snap.Ref
	if a.Track == "commit" {
		label = shortSHA(snap.Ref)
	}
	j := &spec.Job{Action: spec.ActionRestore, Method: a.Method, App: a.Slug, Repo: a.Repo, Dir: a.Dir, Ref: snap.Ref, Snapshot: snap.ID}
	id, err := s.addJob(a.ID, a.Repo, m, spec.ActionRestore, label, snap.Ref, userFrom(r).Label(), "updating")
	if err != nil {
		jsonError(w, 409, err.Error())
		return
	}
	// Don't let automatic updates put straight back what was just undone.
	s.store.db.Exec(`UPDATE apps SET skipped_ref = CASE WHEN latest_ref != ? THEN latest_ref ELSE skipped_ref END, updated_at = ? WHERE id = ?`, snap.Ref, nowDB(), a.ID)
	s.event(r, "Restored a snapshot", a.Repo+" on "+a.MachineName+" to "+label)
	go s.runJob(id, a.ID, m, j, label)
	writeJSON(w, 200, map[string]any{"job_id": id})
}

func (s *Server) machineFromPath(w http.ResponseWriter, r *http.Request) *Machine {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	m, err := s.store.Machine(id)
	if err != nil {
		jsonError(w, 404, "No such machine.")
		return nil
	}
	if !m.Can("manage") {
		jsonError(w, 409, needsManage)
		return nil
	}
	return m
}

func (s *Server) apiPorts(w http.ResponseWriter, r *http.Request) {
	var body struct{ Ports []int }
	if decodeJSON(r, &body) != nil {
		jsonError(w, 400, "Invalid request.")
		return
	}
	m := s.machineFromPath(w, r)
	if m == nil {
		return
	}
	var res struct {
		Busy []int `json:"busy"`
	}
	if err := s.agent(m).do(r.Context(), http.MethodPost, "/api/ports", map[string]any{"ports": body.Ports}, &res); err != nil {
		jsonError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, res)
}

type foundView struct {
	spec.Found
	AppID    int64 `json:"app_id"`   // already in the depot
	Linkable bool  `json:"linkable"` // added by hand, not yet tied to what's running
}

// unlinked: added by hand, so its status and controls don't work yet.
func unlinked(a *App) bool { return a.Method == MethodTrack && !watchable(a) }

func (s *Server) apiScan(w http.ResponseWriter, r *http.Request) {
	m := s.machineFromPath(w, r)
	if m == nil {
		return
	}
	var res struct{ Found []spec.Found }
	if err := s.slowAgent(m).do(r.Context(), http.MethodGet, "/api/scan", nil, &res); err != nil {
		jsonError(w, 502, err.Error())
		return
	}
	apps, _ := s.store.Apps()
	out := []foundView{}
	for _, f := range res.Found {
		v := foundView{Found: f}
		for _, a := range apps {
			if a.MachineID != m.ID {
				continue
			}
			o := a.Options
			if (f.Project != "" && o.ComposeProject == f.Project) || (f.Container != "" && o.Container == f.Container) ||
				(f.Dir != "" && a.Dir == f.Dir) || (unlinked(a) && f.Repo != "" && strings.EqualFold(a.Repo, f.Repo)) {
				v.AppID, v.Linkable = a.ID, unlinked(a)
				if v.Linkable {
					v.Repo = a.Repo
					if v.Version == "" {
						v.Version = a.InstalledRef
					}
				}
			}
		}
		out = append(out, v)
	}
	writeJSON(w, 200, map[string]any{"found": out})
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// apiAdopt starts tracking something found on a machine. Nothing is sent
// to the machine.
func (s *Server) apiAdopt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repo, Project, Container, Dir, Version string
	}
	if decodeJSON(r, &body) != nil {
		jsonError(w, 400, "Invalid request.")
		return
	}
	m := s.machineFromPath(w, r)
	if m == nil {
		return
	}
	full := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(body.Repo), "https://github.com/"), "/")
	version := strings.TrimSpace(body.Version)
	if _, _, ok := splitRepo(full); !ok {
		jsonError(w, 422, "Say which GitHub repo this is, as owner/name.")
		return
	}
	if version == "" {
		jsonError(w, 422, "Say which version is running now.")
		return
	}
	if body.Project == "" && body.Container == "" {
		jsonError(w, 422, "Nothing to adopt.")
		return
	}
	apps, _ := s.store.Apps()
	for _, a := range apps {
		if a.MachineID == m.ID && ((body.Project != "" && a.Options.ComposeProject == body.Project) || (body.Container != "" && a.Options.Container == body.Container)) {
			jsonError(w, 409, "That's already in your depot.")
			return
		}
	}
	var link *App // an app added by hand that this is
	for _, a := range apps {
		if a.MachineID == m.ID && unlinked(a) && ((body.Dir != "" && a.Dir == body.Dir) || (link == nil && strings.EqualFold(a.Repo, full))) {
			link = a
		}
	}
	repo, err := s.gh.Repo(r.Context(), full, s.gh.minutes("cache_repo_minutes"))
	if err != nil {
		jsonError(w, 502, full+": "+err.Error())
		return
	}
	track, label := "release", version
	if fullSHA.MatchString(version) {
		track, label = "commit", shortSHA(version)
	} else if rels, _ := s.gh.Releases(r.Context(), repo.FullName, s.gh.minutes("cache_repo_minutes")); len(rels) == 0 {
		track = "tag"
	} else {
		// Image tags often drop the "v" the release has, or add it.
		for _, rel := range rels {
			if strings.TrimPrefix(rel.TagName, "v") == strings.TrimPrefix(version, "v") {
				version, label = rel.TagName, rel.TagName
			}
		}
	}
	if link != nil {
		// Keep its settings; add only what says where it runs.
		o := link.Options
		o.ComposeProject, o.Container = body.Project, body.Container
		s.store.saveOptions(link.ID, o)
		dir := link.Dir
		if dir == "" {
			dir = body.Dir
		}
		if version != link.InstalledRef {
			s.store.db.Exec(`UPDATE apps SET installed_ref = ?, installed_label = ?, installed_at = ?, notified_ref = '' WHERE id = ?`, version, label, nowDB(), link.ID)
		}
		s.store.db.Exec(`UPDATE apps SET dir = ?, location = ?, updated_at = ? WHERE id = ?`, dir, dir, nowDB(), link.ID)
		s.event(r, "Linked an app", link.Repo+" on "+m.Name)
		go s.checkApps(context.Background())
		writeJSON(w, 200, map[string]any{"app_id": link.ID})
		return
	}
	raw, _ := json.Marshal(AppOptions{ComposeProject: body.Project, Container: body.Container, Private: repo.Private})
	slug := s.store.slugFor(m.ID, repo.Name)
	id, err := s.store.exec(`INSERT INTO apps (repo, description, html_url, slug, machine_id, method, track, branch, dir, location, status,
		installed_ref, installed_label, installed_at, auto_update, notify, options, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, '', ?, ?, 'installed', ?, ?, ?, 0, 1, ?, ?, ?)`,
		repo.FullName, repo.Description, repo.HTMLURL, slug, m.ID, MethodTrack, track, body.Dir, body.Dir, version, label, nowDB(), string(raw), nowDB(), nowDB())
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	s.event(r, "Adopted an app", repo.FullName+" on "+m.Name)
	go s.ensureLogo(context.Background(), repo)
	go func() {
		s.checkUpdates(context.Background())
		s.checkApps(context.Background())
	}()
	writeJSON(w, 200, map[string]any{"app_id": id})
}
