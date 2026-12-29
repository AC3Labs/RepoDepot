package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/AC3Labs/RepoDepot/internal/spec"
)

func TestArchivesCannotWriteOutsideTheFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need extra rights there")
	}
	root := t.TempDir()
	arc := filepath.Join(root, "a.tar.gz")
	f, _ := os.Create(arc)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	link := func(n, to string) {
		tw.WriteHeader(&tar.Header{Name: n, Linkname: to, Typeflag: tar.TypeSymlink, Mode: 0o777})
	}
	file := func(n string) {
		tw.WriteHeader(&tar.Header{Name: n, Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
		tw.Write([]byte("hi\n"))
	}
	// Each link looks harmless by name; together they step out.
	link("b", "a/..")
	link("a", ".")
	file("ok.txt")
	file("b/escaped.txt")
	tw.Close()
	gz.Close()
	f.Close()
	for _, plain := range []bool{false, true} {
		dest := filepath.Join(root, "install")
		if plain {
			link := arc + ".xz"
			if out, err := exec.Command("sh", "-c", "gzip -dc "+arc+" | xz > "+link).CombinedOutput(); err != nil {
				t.Skipf("no xz: %s", out)
			}
			extract(link, "txz", filepath.Join(root, "install-xz"), "never")
		} else if err := extract(arc, "tgz", dest, "never"); err != nil {
			t.Logf("refused: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "escaped.txt")); err == nil {
			t.Fatalf("written outside the folder (xz %v)", plain)
		}
	}
}

func TestSystemAndOccupiedFoldersAreRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux paths")
	}
	a := New(&Config{Token: "0123456789abcdef", AppsDir: "/opt/repodepot/apps"})
	for dir, ok := range map[string]bool{"/etc/systemd/system": false, "/etc/cron.d/x": false, "/usr/local/bin": false, "/var/lib/docker": false,
		"/home/me/.ssh/x": false, "/home/docker/apps/thing": true, "/opt/repodepot/apps/thing": true, "/var/www/thing": true} {
		j := &spec.Job{Action: "install", Method: "source", App: "x", Dir: dir, SourceURL: "http://x"}
		if got := a.validate(j) == nil; got != ok {
			t.Errorf("%s accepted=%v", dir, got)
		}
	}
	dir := filepath.Join(t.TempDir(), "mine")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "photos.txt"), []byte("keep"), 0o644)
	j := &spec.Job{App: "x", Repo: "me/x", Method: "source", Dir: dir}
	if claimDir(j) == nil {
		t.Error("took over a folder with files in it")
	}
	j.Dir = filepath.Join(t.TempDir(), "new")
	if err := claimDir(j); err != nil {
		t.Fatal(err)
	}
	if err := claimDir(j); err != nil {
		t.Errorf("a second try at the same app: %v", err)
	}
	if claimDir(&spec.Job{App: "y", Repo: "me/y", Dir: j.Dir}) == nil {
		t.Error("two apps in one folder")
	}
}

func TestUninstallWithoutDockerRemovesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "app")
	os.MkdirAll(dir, 0o755)
	writeManifest(dir, &spec.Manifest{App: "x", Method: "compose", Compose: "compose.yml", Project: "rd-x"})
	t.Setenv("PATH", t.TempDir())
	dockerCheck.at = time.Time{}
	defer func() { dockerCheck.at = time.Time{} }()
	err := New(&Config{Token: "0123456789abcdef", AppsDir: t.TempDir()}).uninstall(context.Background(), &spec.Job{App: "x", Dir: dir, RemoveData: true}, &jobLog{})
	if err == nil {
		t.Error("reported success")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Error("the folder was deleted")
	}
}

// Every container gone quiet after an update is a failure if it was running
// before, and not if it's a job that runs once.
func TestContainersThatStopAreNotStillUp(t *testing.T) {
	old := healthPoll
	healthPoll = 20 * time.Millisecond
	defer func() { healthPoll = old }()
	docker := useFakeDocker(t, "rd-job")
	os.WriteFile(filepath.Join(docker, "state"), []byte("exited"), 0o644)
	os.WriteFile(filepath.Join(docker, "project"), []byte("rd-job"), 0o644)
	dir := t.TempDir()
	writeManifest(dir, &spec.Manifest{App: "job", Method: "compose", Compose: "compose.yml", Project: "rd-job"})
	a := New(&Config{Token: "0123456789abcdef", AppsDir: t.TempDir()})
	j := &spec.Job{App: "job", Dir: dir, HealthSeconds: 1}
	if a.checkHealth(context.Background(), j, &jobLog{}, true) == nil {
		t.Error("a stopped app passed")
	}
	if err := a.checkHealth(context.Background(), j, &jobLog{}, false); err != nil {
		t.Errorf("a one-off job failed: %v", err)
	}
}
