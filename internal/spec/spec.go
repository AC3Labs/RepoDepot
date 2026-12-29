// Package spec is the wire format between The Repo Depot server and its
// agents. The server decides what to install and where; the agent on the
// target machine carries it out and reports back.
package spec

// Install methods.
const (
	MethodCompose = "compose" // a Docker Compose project from the repo's source
	MethodRelease = "release" // a file attached to a GitHub release
	MethodSource  = "source"  // the repo's source at a ref, plus an optional build command
	// MethodCommand updates software installed some other way (a tracked
	// app) by running its own update command in its folder.
	MethodCommand = "command"
)

// Job actions.
const (
	ActionInstall   = "install"
	ActionUpdate    = "update"
	ActionUninstall = "uninstall"
	// ActionRestore puts an app back the way a snapshot saved it.
	ActionRestore = "restore"
)

// Job is one thing for an agent to do. Everything the agent needs is in
// here; the agent never talks to the server or GitHub's API on its own,
// only downloads the URLs it's given.
type Job struct {
	Action string `json:"action"`
	Method string `json:"method"`
	App    string `json:"app"` // short unique name, used for folders, services and compose projects
	Repo   string `json:"repo"`
	Ref    string `json:"ref"` // tag or commit being installed
	Dir    string `json:"dir"` // install folder on the agent's machine

	// SourceURL is a tarball of the repo at Ref (compose and source methods).
	SourceURL string `json:"source_url,omitempty"`
	// AssetURL / AssetName are the release file (release method).
	AssetURL  string `json:"asset_url,omitempty"`
	AssetName string `json:"asset_name,omitempty"`
	// AssetSHA256, when known (GitHub's digest or the release's checksum
	// file), is checked before anything is installed.
	AssetSHA256 string `json:"asset_sha256,omitempty"`
	// Token, when set, is sent to GitHub with downloads (private repos,
	// rate limits). Never logged.
	Token string `json:"token,omitempty"`

	ComposeFile string `json:"compose_file,omitempty"` // which compose file in the source, e.g. docker-compose.yml
	// GeneratedCompose, when set, is written as ComposeFile first: for
	// repos with only a Dockerfile, the server writes a compose file.
	GeneratedCompose string `json:"generated_compose,omitempty"`
	ComposeOverride  string `json:"compose_override,omitempty"` // YAML merged on top, written as repodepot.override.yml
	Env              string `json:"env,omitempty"`              // written as .env next to the compose file

	PostInstall string `json:"post_install,omitempty"` // shell command run in the install folder after install/update
	Command     string `json:"command,omitempty"`      // command method: the shell command that updates the app

	Service *Service `json:"service,omitempty"` // run the installed program as a system service

	// LinkBinary puts a single installed program on the PATH (Linux:
	// /usr/local/bin/<name>).
	LinkBinary string `json:"link_binary,omitempty"`

	RemoveData bool `json:"remove_data,omitempty"` // uninstall: also delete the install folder and volumes

	// SnapshotKeep > 0 saves the app's folder and Docker volumes before an
	// update (keeping that many) and puts them back if the update fails.
	SnapshotKeep int `json:"snapshot_keep,omitempty"`
	// HealthSeconds > 0 watches the app that long after an install or
	// update and fails the job if it doesn't stay up.
	HealthSeconds int    `json:"health_seconds,omitempty"`
	Snapshot      string `json:"snapshot,omitempty"` // restore: which one
}

// Service runs the installed program in the background and at boot.
type Service struct {
	Exec string `json:"exec"` // program, relative to the install folder's app/ (or absolute)
	Args string `json:"args,omitempty"`
}

// JobState is what an agent reports about a job.
type JobState struct {
	ID       string   `json:"id"`
	Status   string   `json:"status"` // running, done, error
	Log      []string `json:"log"`
	Error    string   `json:"error,omitempty"`
	Location string   `json:"location,omitempty"` // where it ended up, for display
	Started  string   `json:"started"`
	Finished string   `json:"finished,omitempty"`
}

// Health is GET /api/health on an agent.
type Health struct {
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Version  string `json:"version"`
	Docker   bool   `json:"docker"`   // docker and docker compose are usable
	AppsDir  string `json:"apps_dir"` // default install root
	Admin    bool   `json:"admin"`    // running with root/administrator rights
	// Features lists what the agent can do beyond 0.3: "self-update" (0.5).
	Features []string `json:"features,omitempty"`
}

func (h Health) Has(feature string) bool {
	for _, f := range h.Features {
		if f == feature {
			return true
		}
	}
	return false
}

// Manifest is written into every install folder (.repodepot.json) so an
// uninstall removes exactly what the install created.
type Manifest struct {
	App       string   `json:"app"`
	Repo      string   `json:"repo"`
	Method    string   `json:"method"`
	Ref       string   `json:"ref"`
	Compose   string   `json:"compose,omitempty"` // compose file used
	Project   string   `json:"project,omitempty"` // compose project name
	Service   string   `json:"service,omitempty"` // system service name
	Package   string   `json:"package,omitempty"` // .deb package name / .msi file kept for uninstall
	Links     []string `json:"links,omitempty"`   // symlinks created outside the folder
	Installed string   `json:"installed"`
	// Removed is set when the app was uninstalled but its data was kept;
	// the folder is still The Repo Depot's to delete later.
	Removed bool `json:"removed,omitempty"`
	// Partial marks a folder claimed by an install that hasn't finished.
	Partial bool `json:"partial,omitempty"`
}

// Run states an agent reports for an app.
const (
	RunRunning  = "running"
	RunStarting = "starting"
	RunStopped  = "stopped"
	RunFailing  = "failing" // crashed, restarting over and over, or unhealthy
	RunNone     = "none"    // nothing that runs (a command-line tool, say)
)

// AppRef points at an installed app. An app The Repo Depot installed is
// found by its folder; an adopted one by its compose project or container.
type AppRef struct {
	App       string `json:"app"`
	Dir       string `json:"dir,omitempty"`
	Project   string `json:"project,omitempty"`
	Container string `json:"container,omitempty"`
}

type AppStatus struct {
	App    string `json:"app"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

type ControlRequest struct {
	AppRef
	Action string `json:"action"` // start, stop, restart
}

type LogsRequest struct {
	AppRef
	Lines int `json:"lines"`
}

// Snapshot is what was saved before an update.
type Snapshot struct {
	ID      string            `json:"id"`
	App     string            `json:"app"`
	Ref     string            `json:"ref"` // the version that was installed when it was taken
	Created string            `json:"created"`
	Size    int64             `json:"size"`
	Volumes []string          `json:"volumes,omitempty"`
	Images  map[string]string `json:"images,omitempty"` // image name:tag -> image id
}

// Found is something already running on a machine that The Repo Depot
// didn't install.
type Found struct {
	Project   string   `json:"project,omitempty"`
	Container string   `json:"container,omitempty"` // only for containers outside a compose project
	Name      string   `json:"name"`
	Images    []string `json:"images"`
	Dir       string   `json:"dir,omitempty"`
	Repo      string   `json:"repo,omitempty"` // owner/name guessed from image labels, ghcr.io or git
	Version   string   `json:"version,omitempty"`
	State     string   `json:"state"`
}
