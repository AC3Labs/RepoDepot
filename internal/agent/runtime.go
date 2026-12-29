package agent

// What happens to an app after it's installed: is it running, start/stop/
// restart, its logs, which ports are taken, and what else is running here.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

// target is what there is to look at or control for one app.
type target struct {
	project   string // compose project
	container string // a single container
	service   string // system service
}

func (t target) empty() bool { return t.project == "" && t.container == "" && t.service == "" }

var dockerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func (a *Agent) targetOf(r spec.AppRef) (target, error) {
	for _, v := range []string{r.Project, r.Container} {
		if v != "" && !dockerName.MatchString(v) {
			return target{}, fmt.Errorf("%q isn't a Docker name", v)
		}
	}
	if r.Project != "" || r.Container != "" {
		return target{project: r.Project, container: r.Container}, nil
	}
	if !validAppName(r.App) {
		return target{}, errors.New("bad app name")
	}
	dir := r.Dir
	if dir == "" {
		dir = filepath.Join(a.cfg.AppsDir, r.App)
	}
	m := readManifest(filepath.Clean(dir))
	if m == nil || m.Removed {
		return target{}, nil
	}
	return target{project: m.Project, service: m.Service}, nil
}

func output(ctx context.Context, name string, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errOut.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.String(), errors.New(msg)
	}
	return out.String(), nil
}

// container is the part of `docker inspect` this agent reads.
type container struct {
	ID    string `json:"Id"`
	Name  string
	Image string // image id
	State struct {
		Status   string
		ExitCode int
		Health   *struct{ Status string }
	}
	RestartCount int
	Config       struct {
		Image  string
		Labels map[string]string
	}
}

// containers lists the containers of a compose project, one by name, or
// (both empty) all of them.
func containers(ctx context.Context, project, name string) ([]container, error) {
	args := []string{"ps", "-a", "-q", "--no-trunc"}
	if project != "" {
		args = append(args, "--filter", "label=com.docker.compose.project="+project)
	}
	ids := []string{name}
	if name == "" {
		out, err := output(ctx, "docker", args...)
		if err != nil {
			return nil, err
		}
		ids = strings.Fields(out)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	out, err := output(ctx, "docker", append([]string{"inspect", "--type", "container"}, ids...)...)
	if err != nil {
		return nil, err
	}
	var list []container
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, err
	}
	return list, nil
}

// runState sums up a set of containers.
func runState(list []container) (string, string) {
	var running, starting int
	var bad []string
	for _, c := range list {
		name := strings.TrimPrefix(c.Name, "/")
		health := ""
		if c.State.Health != nil {
			health = c.State.Health.Status
		}
		switch c.State.Status {
		case "running":
			switch health {
			case "unhealthy":
				bad = append(bad, name+" is unhealthy")
			case "starting":
				starting++
			default:
				running++
			}
		case "restarting":
			bad = append(bad, fmt.Sprintf("%s keeps restarting (exit %d)", name, c.State.ExitCode))
		case "dead":
			bad = append(bad, name+" is dead")
		case "exited":
			switch c.State.ExitCode {
			case 0, 130, 137, 143: // finished, or stopped by a signal
			default:
				bad = append(bad, fmt.Sprintf("%s stopped with exit code %d", name, c.State.ExitCode))
			}
		}
	}
	switch {
	case len(bad) > 0:
		return spec.RunFailing, strings.Join(bad, "; ")
	case starting > 0:
		return spec.RunStarting, ""
	case running > 0:
		return spec.RunRunning, fmt.Sprintf("%d of %d containers running", running, len(list))
	}
	return spec.RunStopped, ""
}

func serviceState(ctx context.Context, name string) (string, string) {
	if runtime.GOOS == "windows" {
		out, err := output(ctx, "sc.exe", "query", name)
		switch {
		case err != nil:
			return spec.RunStopped, "the service isn't installed"
		case strings.Contains(out, "RUNNING"):
			return spec.RunRunning, ""
		case strings.Contains(out, "PENDING"):
			return spec.RunStarting, ""
		}
		return spec.RunStopped, ""
	}
	out, _ := output(ctx, "systemctl", "is-active", name)
	switch strings.TrimSpace(out) {
	case "active":
		return spec.RunRunning, ""
	case "activating", "reloading":
		return spec.RunStarting, ""
	case "failed":
		return spec.RunFailing, "the service failed"
	}
	return spec.RunStopped, ""
}

func (a *Agent) state(ctx context.Context, t target) (string, string) {
	switch {
	case t.project != "" || t.container != "":
		list, err := containers(ctx, t.project, t.container)
		if err != nil {
			if t.container != "" {
				return spec.RunStopped, "no such container"
			}
			return "", err.Error()
		}
		return runState(list)
	case t.service != "":
		return serviceState(ctx, t.service)
	}
	return spec.RunNone, ""
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		writeJSON(w, 400, map[string]string{"message": "invalid request: " + err.Error()})
		return false
	}
	return true
}

func fail(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"message": err.Error()})
}

func (a *Agent) handleStatus(w http.ResponseWriter, r *http.Request) {
	var req struct{ Apps []spec.AppRef }
	if !readJSON(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	out := []spec.AppStatus{}
	for _, ref := range req.Apps {
		t, err := a.targetOf(ref)
		if err != nil {
			continue
		}
		state, detail := a.state(ctx, t)
		out = append(out, spec.AppStatus{App: ref.App, State: state, Detail: detail})
	}
	writeJSON(w, 200, map[string]any{"apps": out})
}

func (a *Agent) handleControl(w http.ResponseWriter, r *http.Request) {
	var req spec.ControlRequest
	if !readJSON(w, r, &req) {
		return
	}
	switch req.Action {
	case "start", "stop", "restart":
	default:
		fail(w, 400, errors.New("unknown action"))
		return
	}
	t, err := a.targetOf(req.AppRef)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if a.jobs.busy(req.App) {
		fail(w, 409, errors.New("wait for the running job to finish first"))
		return
	}
	// Not the request's context: a half-done restart is worse than a slow one.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	switch {
	case t.project != "":
		_, err = output(ctx, "docker", "compose", "-p", t.project, req.Action)
	case t.container != "":
		_, err = output(ctx, "docker", req.Action, t.container)
	case t.service != "":
		err = controlService(ctx, t.service, req.Action)
	default:
		err = errors.New("there's nothing to " + req.Action + ": this app doesn't run in the background")
	}
	if err != nil {
		fail(w, 500, err)
		return
	}
	state, detail := a.state(ctx, t)
	writeJSON(w, 200, spec.AppStatus{App: req.App, State: state, Detail: detail})
}

func controlService(ctx context.Context, name, action string) error {
	if runtime.GOOS != "windows" {
		_, err := output(ctx, "systemctl", action, name)
		return err
	}
	if action != "start" {
		if _, err := output(ctx, "sc.exe", "stop", name); err != nil && action == "stop" {
			return err
		}
		for i := 0; i < 40; i++ {
			if s, _ := serviceState(ctx, name); s == spec.RunStopped {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if action != "stop" {
		_, err := output(ctx, "sc.exe", "start", name)
		return err
	}
	return nil
}

func (a *Agent) handleLogs(w http.ResponseWriter, r *http.Request) {
	var req spec.LogsRequest
	if !readJSON(w, r, &req) {
		return
	}
	t, err := a.targetOf(req.AppRef)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if req.Lines < 1 || req.Lines > 2000 {
		req.Lines = 300
	}
	n := strconv.Itoa(req.Lines)
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch {
	case t.project != "":
		cmd = exec.CommandContext(ctx, "docker", "compose", "-p", t.project, "logs", "--no-color", "--timestamps", "--tail", n)
	case t.container != "":
		cmd = exec.CommandContext(ctx, "docker", "logs", "--timestamps", "--tail", n, t.container)
	case t.service != "" && runtime.GOOS != "windows":
		cmd = exec.CommandContext(ctx, "journalctl", "-u", t.service, "-n", n, "--no-pager")
	case t.service != "":
		writeJSON(w, 200, map[string]string{"text": "Windows services don't keep their output, so there's no log to show. Look in the app's own folder or the Windows Event Viewer."})
		return
	default:
		writeJSON(w, 200, map[string]string{"text": "This app doesn't run in the background, so it has no log."})
		return
	}
	out, err := cmd.CombinedOutput() // a container's stderr is part of its log
	if err != nil && len(out) == 0 {
		fail(w, 500, err)
		return
	}
	if len(out) > 512<<10 {
		out = out[len(out)-512<<10:]
	}
	writeJSON(w, 200, map[string]string{"text": string(out)})
}

// handlePorts answers which of these TCP ports something already has.
func (a *Agent) handlePorts(w http.ResponseWriter, r *http.Request) {
	var req struct{ Ports []int }
	if !readJSON(w, r, &req) {
		return
	}
	busy := []int{}
	for i, p := range req.Ports {
		if i >= 100 || p < 1 || p > 65535 {
			continue
		}
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(p))
		if err != nil {
			busy = append(busy, p)
			continue
		}
		ln.Close()
	}
	writeJSON(w, 200, map[string]any{"busy": busy})
}

// ---- finding what's already here ----

var (
	githubRepo = regexp.MustCompile(`github\.com[/:]([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)
	ghcrImage  = regexp.MustCompile(`^ghcr\.io/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:[:@].*)?$`)
	versionTag = regexp.MustCompile(`^[vV]?\d+(\.\d+)+([-+][A-Za-z0-9.]+)?$`)
)

// gitCheckout reads a folder's GitHub origin and current commit, without
// needing git installed.
func gitCheckout(dir string) (repo, head string) {
	cfg, err := os.ReadFile(filepath.Join(dir, ".git", "config"))
	if err != nil {
		return "", ""
	}
	origin := false
	for _, line := range strings.Split(string(cfg), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			origin = line == `[remote "origin"]`
		} else if k, v, ok := strings.Cut(line, "="); origin && ok && strings.TrimSpace(k) == "url" {
			if m := githubRepo.FindStringSubmatch(strings.TrimSpace(v)); m != nil {
				repo = m[1]
			}
		}
	}
	raw, _ := os.ReadFile(filepath.Join(dir, ".git", "HEAD"))
	head = strings.TrimSpace(string(raw))
	if ref, ok := strings.CutPrefix(head, "ref: "); ok {
		head = ""
		if raw, err := os.ReadFile(filepath.Join(dir, ".git", filepath.FromSlash(filepath.Clean("/"+ref)))); err == nil {
			head = strings.TrimSpace(string(raw))
		}
	}
	return repo, head
}

func describe(f *spec.Found, c container) {
	f.Images = append(f.Images, c.Config.Image)
	l := c.Config.Labels
	repo := ""
	if m := ghcrImage.FindStringSubmatch(c.Config.Image); m != nil {
		repo = m[1]
	}
	if m := githubRepo.FindStringSubmatch(l["org.opencontainers.image.source"]); m != nil && (repo != "" || f.Repo == "") {
		repo = m[1]
	}
	if repo == "" {
		return
	}
	f.Repo = repo
	version := l["org.opencontainers.image.version"]
	if i := strings.LastIndex(c.Config.Image, ":"); !versionTag.MatchString(version) && i > 0 {
		version = c.Config.Image[i+1:]
	}
	if versionTag.MatchString(version) {
		f.Version = version
	}
}

func (a *Agent) handleScan(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if !dockerUsable(ctx) {
		fail(w, 422, errors.New("Docker isn't available on this machine"))
		return
	}
	list, err := containers(ctx, "", "")
	if err != nil {
		fail(w, 500, err)
		return
	}
	groups := map[string][]container{}
	for _, c := range list {
		project := c.Config.Labels["com.docker.compose.project"]
		if strings.HasPrefix(project, "rd-") {
			continue // ours
		}
		key := "p:" + project
		if project == "" {
			key = "c:" + strings.TrimPrefix(c.Name, "/")
		}
		groups[key] = append(groups[key], c)
	}
	found := []spec.Found{}
	for key, cs := range groups {
		f := spec.Found{Name: key[2:]}
		if key[0] == 'p' {
			f.Project = f.Name
			f.Dir = cs[0].Config.Labels["com.docker.compose.project.working_dir"]
		} else {
			f.Container = f.Name
		}
		for _, c := range cs {
			describe(&f, c)
		}
		if f.Dir != "" {
			if repo, head := gitCheckout(f.Dir); repo != "" {
				// A checkout says what the project is; an image may only be
				// one of the things it uses.
				if !strings.EqualFold(repo, f.Repo) {
					f.Repo, f.Version = repo, head
				} else if f.Version == "" {
					f.Version = head
				}
			}
		}
		f.State, _ = runState(cs)
		sort.Strings(f.Images)
		found = append(found, f)
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Name < found[j].Name })
	writeJSON(w, 200, map[string]any{"found": found})
}
