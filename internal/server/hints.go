package server

// What a project will ask for: the settings in its .env example and the
// ports its compose file publishes.

import (
	"context"
	"path"
	"regexp"
	"strconv"
	"strings"
)

type EnvField struct {
	Key     string `json:"key"`
	Default string `json:"default"`
	Help    string `json:"help"`
	Secret  bool   `json:"secret"`
}

type PortUse struct {
	Var  string `json:"var"` // the .env setting that moves it, if any
	Port int    `json:"port"`
}

var envExamples = []string{".env.example", ".env.sample", ".env.template", ".env.dist", "env.example", "example.env", "sample.env"}

func (s *Server) setupHints(ctx context.Context, in *Inspection, root []ContentEntry) {
	in.EnvFields, in.Ports = []EnvField{}, []PortUse{}
	if len(in.ComposeFiles) == 0 {
		return
	}
	full, compose := in.Repo.FullName, in.ComposeFiles[0]
	dir := path.Dir(compose)
	list := root
	if dir != "." {
		list, _ = s.gh.Contents(ctx, full, dir)
	}
	env := ""
	for _, want := range envExamples {
		for _, e := range list {
			if env == "" && e.Type == "file" && strings.EqualFold(e.Name, want) {
				env = path.Join(dir, e.Name)
			}
		}
	}
	if env != "" {
		if text, err := s.gh.FileText(ctx, full, "", env); err == nil {
			in.EnvFields = parseEnvExample(text)
		}
	}
	if text, err := s.gh.FileText(ctx, full, "", compose); err == nil {
		in.Ports = parsePorts(text)
	}
}

var (
	envLine    = regexp.MustCompile(`^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*?)\s*$`)
	secretName = regexp.MustCompile(`(?i)pass|secret|token|key`)
)

func parseEnvExample(text string) []EnvField {
	out := []EnvField{}
	var help []string
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") {
			if c := strings.TrimSpace(strings.Trim(t, "#=- ")); c != "" && !envLine.MatchString(c) {
				help = append(help, c)
			}
			continue
		}
		m := envLine.FindStringSubmatch(t)
		if m == nil {
			help = nil
			continue
		}
		v := m[2]
		if len(v) > 1 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		h := strings.Join(help, " ")
		if len(h) > 300 {
			h = h[:300] + "…"
		}
		help = nil
		if !seen[m[1]] && len(out) < 60 {
			seen[m[1]] = true
			out = append(out, EnvField{Key: m[1], Default: v, Help: h, Secret: secretName.MatchString(m[1])})
		}
	}
	return out
}

// "8080:80", "127.0.0.1:8080:80/tcp", "${PORT:-8080}:80"
var portLine = regexp.MustCompile(`^\s*-\s*["']?(?:\d{1,3}(?:\.\d{1,3}){3}:)?(?:(\d{1,5})|\$\{([A-Za-z_][A-Za-z0-9_]*)(?::?-(\d{1,5}))?\}):\d{1,5}(/tcp)?["']?\s*(?:#.*)?$`)

func parsePorts(compose string) []PortUse {
	out := []PortUse{}
	for _, line := range strings.Split(compose, "\n") {
		m := portLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1] + m[3])
		if m[2] == "" && (n < 1 || n > 65535) {
			continue
		}
		out = append(out, PortUse{Var: m[2], Port: n})
	}
	return out
}
