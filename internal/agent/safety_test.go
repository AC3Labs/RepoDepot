package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

// A stand-in for the docker command: containers are a state file, volumes
// are real folders. A compose file containing BROKEN crash-loops and spoils
// the volume's data, the way a bad update would.
const fakeDocker = `#!/bin/sh
F="$FAKE_DOCKER"
echo "$*" >> "$F/calls"
case "$1" in
compose)
  [ "$2" = version ] && exit 0
  shift; project=""; file=""
  while :; do
    case "$1" in
      -p) project="$2"; shift 2;;
      -f) [ -z "$file" ] && file="$2"; shift 2;;
      *) break;;
    esac
  done
  case "$1" in
    up)
      echo "$project" > "$F/project"
      if [ -n "$file" ] && grep -q BROKEN "$file"; then
        echo restarting > "$F/state"; echo spoiled > "$F/vol/${project}_data/db"
      else echo running > "$F/state"; fi;;
    stop) echo exited > "$F/state";;
    start|restart) echo running > "$F/state";;
    down) rm -f "$F/state";;
    logs) echo "web-1 | hello from $project";;
  esac;;
ps) [ -f "$F/state" ] && echo c1; exit 0;;
inspect)
  state=$(cat "$F/state"); code=0; [ $state = restarting ] && code=1
  cat <<J
[{"Id":"c1","Name":"/web-1","Image":"sha256:old","RestartCount":0,"State":{"Status":"$state","ExitCode":$code},
"Config":{"Image":"ghcr.io/me/tool:1.0.0","Labels":{"com.docker.compose.project":"$(cat $F/project)"}}}]
J
  ;;
volume) echo "$(cat $F/project)_data";;
tag) ;;
run)
  shift; data=""; snap=""
  while :; do
    case "$1" in
      --rm) shift;;
      -v) case "$2" in *:/data*) data="$F/vol/${2%%:*}";; *:/snap*) snap="${2%%:*}";; esac; shift 2;;
      *) break;;
    esac
  done
  shift
  if [ "$1" = sh ]; then
    sh -c "$(printf '%s' "$3" | sed "s#/snap#$snap#g; s#/data#$data#g")"
  else
    n=$#; i=0
    while [ $i -lt $n ]; do
      v=$(printf '%s' "$1" | sed "s#^/snap#$snap#; s#^/data#$data#"); shift; set -- "$@" "$v"; i=$((i+1))
    done
    "$@"
  fi;;
esac
`

func useFakeDocker(t *testing.T, project string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in docker is a shell script")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDocker), 0o755)
	os.MkdirAll(filepath.Join(dir, "vol", project+"_data"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER", dir)
	dockerCheck.at = time.Time{}
	t.Cleanup(func() { dockerCheck.at = time.Time{} })
	return dir
}

func read(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func TestFailedUpdateIsRolledBackAndSnapshotsRestore(t *testing.T) {
	old := healthPoll
	healthPoll = 20 * time.Millisecond
	defer func() { healthPoll = old }()
	docker := useFakeDocker(t, "rd-tool")
	volume := filepath.Join(docker, "vol", "rd-tool_data", "db")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := strings.TrimPrefix(r.URL.Path, "/")
		body := "services: {web: {image: x}} # " + v + "\n"
		if v == "v3" {
			body = "services: {web: {image: x}} # BROKEN\n"
		}
		w.Write(makeTgz(t, map[string]string{"tool-" + v + "/compose.yaml": body}))
	}))
	defer srv.Close()

	a := New(&Config{Token: strings.Repeat("t", 24), AppsDir: filepath.Join(t.TempDir(), "apps")})
	job := func(action, ref string) *spec.Job {
		j := &spec.Job{Action: action, Method: spec.MethodCompose, App: "tool", Repo: "me/tool", Ref: ref,
			SourceURL: srv.URL + "/" + ref, SnapshotKeep: 2, HealthSeconds: 1}
		if err := a.validate(j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	run := func(j *spec.Job) (string, error) {
		l := &jobLog{}
		_, err := a.run(context.Background(), j, l)
		return strings.Join(l.snapshot(), "\n"), err
	}

	if log, err := run(job(spec.ActionInstall, "v1")); err != nil {
		t.Fatalf("install: %v\n%s", err, log)
	}
	dir := filepath.Join(a.cfg.AppsDir, "tool")
	os.WriteFile(volume, []byte("v1 data"), 0o644)
	os.WriteFile(filepath.Join(dir, "settings.txt"), []byte("mine"), 0o600)

	if log, err := run(job(spec.ActionUpdate, "v2")); err != nil {
		t.Fatalf("update: %v\n%s", err, log)
	}
	if got := a.snapshots("tool"); len(got) != 1 || got[0].Ref != "v1" || len(got[0].Volumes) != 1 {
		t.Fatalf("snapshots after update: %+v", got)
	}

	os.WriteFile(volume, []byte("v2 data"), 0o644)
	time.Sleep(5 * time.Millisecond) // snapshot ids are timestamps
	log, err := run(job(spec.ActionUpdate, "v3"))
	if err == nil || !strings.Contains(err.Error(), "v2 was put back") {
		t.Fatalf("broken update: %v\n%s", err, log)
	}
	if m := readManifest(dir); m.Ref != "v2" {
		t.Fatalf("manifest after rollback: %+v", m)
	}
	if got := read(t, volume); got != "v2 data" {
		t.Fatalf("volume after rollback: %q", got)
	}
	if got := read(t, filepath.Join(dir, "compose.yaml")); strings.Contains(got, "BROKEN") {
		t.Fatalf("files after rollback: %q", got)
	}
	if read(t, filepath.Join(dir, "settings.txt")) != "mine" || read(t, filepath.Join(docker, "state")) != "running" {
		t.Fatal("the app wasn't left as it was")
	}
	if !strings.Contains(read(t, filepath.Join(docker, "calls")), "tag sha256:old ghcr.io/me/tool:1.0.0") {
		t.Fatal("the old image wasn't tagged back")
	}

	// Restoring by hand: the oldest snapshot goes back to v1.
	list := a.snapshots("tool")
	j := job(spec.ActionUpdate, "v1")
	j.Action, j.Snapshot = spec.ActionRestore, list[len(list)-1].ID
	if log, err := run(j); err != nil {
		t.Fatalf("restore: %v\n%s", err, log)
	}
	if read(t, volume) != "v1 data" || readManifest(dir).Ref != "v1" {
		t.Fatalf("after restore: %q %+v", read(t, volume), readManifest(dir))
	}

	// A damaged snapshot changes nothing.
	os.WriteFile(filepath.Join(a.snapshotDir("tool"), j.Snapshot, "files.tgz"), []byte("junk"), 0o600)
	os.WriteFile(volume, []byte("keep me"), 0o644)
	if _, err := run(j); err == nil || read(t, volume) != "keep me" || read(t, filepath.Join(docker, "state")) != "running" {
		t.Fatalf("damaged snapshot: %v", err)
	}

	// Status, controls and logs.
	ctx := context.Background()
	tg, err := a.targetOf(spec.AppRef{App: "tool"})
	if err != nil || tg.project != "rd-tool" {
		t.Fatalf("target: %+v %v", tg, err)
	}
	if st, _ := a.state(ctx, tg); st != spec.RunRunning {
		t.Fatalf("state %q", st)
	}
	req := httptest.NewRequest("POST", "/api/control", strings.NewReader(`{"app":"tool","action":"stop"}`))
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"stopped"`) {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{`{"app":"tool","action":"rm"}`, `{"project":"--help","action":"stop"}`} {
		req = httptest.NewRequest("POST", "/api/control", strings.NewReader(bad))
		req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
		rec = httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != 400 {
			t.Fatalf("%s: %d", bad, rec.Code)
		}
	}
}

func TestDescribeAndGitCheckout(t *testing.T) {
	c := container{}
	c.Config.Image = "ghcr.io/acme/widget:2.3.1"
	f := spec.Found{}
	describe(&f, c)
	if f.Repo != "acme/widget" || f.Version != "2.3.1" {
		t.Fatalf("%+v", f)
	}
	db := container{}
	db.Config.Image = "postgres:16"
	db.Config.Labels = map[string]string{"org.opencontainers.image.source": "https://github.com/docker-library/postgres"}
	describe(&f, db)
	if f.Repo != "acme/widget" {
		t.Fatalf("a database took over the project: %+v", f)
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, ".git", "refs", "heads"), 0o755)
	os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@github.com:acme/thing.git\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), []byte(strings.Repeat("a", 40)+"\n"), 0o644)
	if repo, head := gitCheckout(dir); repo != "acme/thing" || head != strings.Repeat("a", 40) {
		t.Fatal(repo, head)
	}
}
