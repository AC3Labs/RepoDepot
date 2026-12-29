package agent

// Updates that can be undone: save the app's folder and Docker volumes,
// update, watch it, and put the old one back if it doesn't stay up.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

// The image used to read and write Docker volumes.
const volumeHelper = "busybox:stable"

// How often the health check looks. A variable so tests can speed it up.
var healthPoll = 3 * time.Second

func (a *Agent) snapshotDir(app string) string {
	return filepath.Join(a.cfg.AppsDir, ".snapshots", app)
}

// installSafely wraps an install or update in a snapshot and a health check.
func (a *Agent) installSafely(ctx context.Context, j *spec.Job, l *jobLog) (string, error) {
	old := readManifest(j.Dir)
	var snap *spec.Snapshot
	// Looked at before anything is stopped, to tell a crash from a one-off job.
	wasRunning := false
	if j.Action == spec.ActionUpdate && j.HealthSeconds > 0 && old != nil && old.Project != "" {
		s, _ := a.state(ctx, target{project: old.Project})
		wasRunning = s == spec.RunRunning
	}
	// Packages change files all over the system; a folder can't undo that.
	if j.Action == spec.ActionUpdate && j.SnapshotKeep > 0 && old != nil && !old.Removed && !old.Partial && old.Package == "" {
		var err error
		if snap, err = a.takeSnapshot(ctx, j, l, old); err != nil {
			a.startAgain(ctx, l, old)
			return "", fmt.Errorf("couldn't save a snapshot, so nothing was updated: %w", err)
		}
	}
	location, err := a.install(ctx, j, l)
	if err == nil {
		err = a.checkHealth(ctx, j, l, wasRunning)
	}
	if err != nil && snap != nil {
		l.Printf("✗ %v", err)
		l.Printf("Putting back %s", snap.Ref)
		if rerr := a.restore(ctx, j, l, snap.ID); rerr != nil {
			return "", fmt.Errorf("the update failed (%v), and putting the old version back failed too: %w. The snapshot is in %s", err, rerr, filepath.Join(a.snapshotDir(j.App), snap.ID))
		}
		return "", fmt.Errorf("the update failed, so %s was put back with its data: %w", snap.Ref, err)
	}
	if err == nil {
		a.prune(j.App, j.SnapshotKeep)
	}
	return location, err
}

// checkHealth watches what was just started until the time is up, failing
// as soon as something crashes.
func (a *Agent) checkHealth(ctx context.Context, j *spec.Job, l *jobLog, wasRunning bool) error {
	m := readManifest(j.Dir)
	if j.HealthSeconds <= 0 || m == nil || (m.Project == "" && m.Service == "") {
		return nil
	}
	t := target{project: m.Project, service: m.Service}
	l.Printf("Watching it for %d seconds", j.HealthSeconds)
	deadline := time.Now().Add(time.Duration(j.HealthSeconds) * time.Second)
	restarts := map[string]int{}
	for {
		state, detail := a.state(ctx, t)
		if state == spec.RunFailing {
			return fmt.Errorf("it didn't stay up: %s", detail)
		}
		if t.project != "" {
			list, err := containers(ctx, t.project, "")
			if err != nil {
				return err
			}
			for _, c := range list {
				before, seen := restarts[c.ID]
				if seen && c.RestartCount > before {
					return fmt.Errorf("it didn't stay up: %s restarted", strings.TrimPrefix(c.Name, "/"))
				}
				restarts[c.ID] = c.RestartCount
			}
		}
		if !time.Now().Before(deadline) {
			switch {
			case state == spec.RunStarting:
				l.Printf("It's still starting; its own health check hasn't passed yet")
			case state == spec.RunStopped && t.service != "":
				return errors.New("it didn't stay up: the service stopped")
			case state == spec.RunStopped && wasRunning:
				return errors.New("it didn't stay up: it was running before the update and every container has stopped")
			case state == spec.RunStopped:
				l.Printf("Its containers have finished and stopped")
			default:
				l.Printf("✓ Still up")
			}
			return nil
		}
		time.Sleep(healthPoll)
	}
}

func (a *Agent) takeSnapshot(ctx context.Context, j *spec.Job, l *jobLog, m *spec.Manifest) (snap *spec.Snapshot, err error) {
	now := time.Now().UTC()
	snap = &spec.Snapshot{ID: now.Format("20060102-150405.000"), App: j.App, Ref: m.Ref, Created: now.Format(time.RFC3339), Images: map[string]string{}}
	root := a.snapshotDir(j.App)
	tmp := filepath.Join(root, snap.ID+".partial")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	l.Printf("Saving a snapshot of %s before updating", m.Ref)

	if m.Project != "" {
		list, err := containers(ctx, m.Project, "")
		if err != nil {
			return nil, err
		}
		for _, c := range list {
			if c.Config.Image != "" && c.Image != "" && !strings.Contains(c.Config.Image, "@") {
				snap.Images[c.Config.Image] = c.Image
			}
		}
		out, err := output(ctx, "docker", "volume", "ls", "-q", "--filter", "label=com.docker.compose.project="+m.Project)
		if err != nil {
			return nil, err
		}
		snap.Volumes = strings.Fields(out)
		// Stopped, so databases are copied in one piece.
		if err := runCmd(ctx, l, j.Dir, nil, "docker", append(composeArgs(m, j.Dir), "stop")...); err != nil {
			return nil, err
		}
	}
	if m.Service != "" {
		stopService(ctx, l, m.Service)
	}
	if err := runCmd(ctx, l, j.Dir, nil, "tar", "-czf", filepath.Join(tmp, "files.tgz"), "--exclude=./app.old", "--exclude=./app.new", "--exclude=./.download-*", "-C", j.Dir, "."); err != nil {
		return nil, err
	}
	for _, v := range snap.Volumes {
		if err := runCmd(ctx, l, j.Dir, nil, "docker", "run", "--rm", "-v", v+":/data:ro", "-v", tmp+":/snap", volumeHelper,
			"tar", "-czf", "/snap/vol-"+v+".tgz", "-C", "/data", "."); err != nil {
			return nil, fmt.Errorf("volume %s: %w", v, err)
		}
	}
	filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				snap.Size += info.Size()
			}
		}
		return nil
	})
	raw, _ := json.MarshalIndent(snap, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "snapshot.json"), raw, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, filepath.Join(root, snap.ID)); err != nil {
		return nil, err
	}
	return snap, nil
}

// startAgain undoes the stop when a snapshot couldn't be made.
func (a *Agent) startAgain(ctx context.Context, l *jobLog, m *spec.Manifest) {
	if m.Project != "" {
		runCmd(ctx, l, "", nil, "docker", "compose", "-p", m.Project, "start")
	}
	if m.Service != "" {
		controlService(ctx, m.Service, "start")
	}
}

func (a *Agent) snapshots(app string) []spec.Snapshot {
	out := []spec.Snapshot{}
	entries, _ := os.ReadDir(a.snapshotDir(app))
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(a.snapshotDir(app), e.Name(), "snapshot.json"))
		var s spec.Snapshot
		if err == nil && json.Unmarshal(raw, &s) == nil && s.ID == e.Name() {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].ID > out[k].ID }) // newest first
	return out
}

func (a *Agent) prune(app string, keep int) {
	if keep <= 0 {
		return
	}
	for i, s := range a.snapshots(app) {
		if i >= keep {
			os.RemoveAll(filepath.Join(a.snapshotDir(app), s.ID))
		}
	}
}

// restore puts the folder, volumes and images back as they were.
func (a *Agent) restore(ctx context.Context, j *spec.Job, l *jobLog, id string) error {
	from := filepath.Join(a.snapshotDir(j.App), id)
	raw, err := os.ReadFile(filepath.Join(from, "snapshot.json"))
	if err != nil {
		return errors.New("that snapshot isn't on this machine any more")
	}
	var snap spec.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("the snapshot's description is damaged: %w", err)
	}
	// Read every archive all the way through before anything is removed.
	archives := []string{"files.tgz"}
	for _, v := range snap.Volumes {
		if !dockerName.MatchString(v) {
			return fmt.Errorf("bad volume name %q in the snapshot", v)
		}
		archives = append(archives, "vol-"+v+".tgz")
	}
	for _, f := range archives {
		if _, err := output(ctx, "tar", "-tzf", filepath.Join(from, f)); err != nil {
			return fmt.Errorf("the snapshot's %s is damaged, so nothing was changed: %w", f, err)
		}
	}
	now := readManifest(j.Dir)
	if m := now; m != nil {
		if m.Project != "" {
			if err := runCmd(ctx, l, j.Dir, nil, "docker", append(composeArgs(m, j.Dir), "down", "--remove-orphans")...); err != nil {
				return err
			}
		}
		if m.Service != "" {
			stopService(ctx, l, m.Service)
		}
	}
	aside := j.Dir + ".replaced"
	if _, err := os.Stat(aside); err == nil {
		return fmt.Errorf("%s is left over from an earlier restore; move it away first", aside)
	}
	if err := os.Rename(j.Dir, aside); err != nil && !os.IsNotExist(err) {
		if now != nil {
			a.startAgain(ctx, l, now) // nothing was changed; don't leave it down
		}
		return err
	}
	if err := os.MkdirAll(j.Dir, 0o755); err != nil {
		return err
	}
	if err := runCmd(ctx, l, j.Dir, nil, "tar", "-xzpf", filepath.Join(from, "files.tgz"), "-C", j.Dir); err != nil {
		os.RemoveAll(j.Dir)
		os.Rename(aside, j.Dir)
		return err
	}
	os.RemoveAll(aside)
	for _, v := range snap.Volumes {
		if err := runCmd(ctx, l, j.Dir, nil, "docker", "run", "--rm", "-v", v+":/data", "-v", from+":/snap:ro", volumeHelper,
			"sh", "-c", "find /data -mindepth 1 -delete && tar -xzpf '/snap/vol-"+v+".tgz' -C /data"); err != nil {
			return fmt.Errorf("volume %s: %w", v, err)
		}
	}
	for name, image := range snap.Images {
		if err := runCmd(ctx, l, j.Dir, nil, "docker", "tag", image, name); err != nil {
			l.Printf("  (the old image for %s is gone; using what's there)", name)
		}
	}
	m := readManifest(j.Dir)
	if m == nil {
		return errors.New("the snapshot has no .repodepot.json")
	}
	if m.Project != "" {
		if err := runCmd(ctx, l, j.Dir, nil, "docker", append(composeArgs(m, j.Dir), "up", "-d", "--remove-orphans")...); err != nil {
			return err
		}
	}
	if m.Service != "" {
		if err := controlService(ctx, m.Service, "restart"); err != nil {
			return err
		}
	}
	l.Printf("✓ Restored %s", snap.Ref)
	return nil
}

func (a *Agent) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	app := r.URL.Query().Get("app")
	if !validAppName(app) {
		fail(w, 400, errors.New("bad app name"))
		return
	}
	writeJSON(w, 200, map[string]any{"snapshots": a.snapshots(app)})
}
