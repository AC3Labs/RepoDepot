package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPastedRepo(t *testing.T) {
	for in, want := range map[string]struct {
		full string
		link bool
	}{
		"https://github.com/gigabytegrove/monita":    {"gigabytegrove/monita", true},
		"github.com/a/b.git":                         {"a/b", true},
		"git@github.com:a/b.git":                     {"a/b", true},
		"https://www.github.com/a/b/tree/main?tab=x": {"a/b", true},
		"gigabytegrove/monita":                       {"gigabytegrove/monita", false},
		"https://github.com/gigabytegrove":           {"", false},
		"photo backup":                               {"", false},
		"ci/cd pipeline tools":                       {"", false},
	} {
		full, link := pastedRepo(in)
		if full != want.full || link != want.link {
			t.Errorf("%q: got %q %v", in, full, link)
		}
	}
}

// Some organisations refuse long-lived tokens even for their public repos.
func TestLinkOpensWhenTheOwnerRefusesTheToken(t *testing.T) {
	gh := newFakeGitHub(t)
	s, b := signedIn(t, gh)
	strict := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/org/app" && r.Header.Get("Authorization") == "":
			w.Write([]byte(`{"full_name":"org/app","name":"app","owner":{"login":"org"}}`))
		case r.URL.Path == "/repos/org/app", r.URL.Path == "/repos/org/locked":
			w.WriteHeader(403)
			w.Write([]byte(`{"message":"The 'org' organization forbids that token."}`))
		default:
			w.WriteHeader(404)
			w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	t.Cleanup(strict.Close)
	s.settings.Set("github_api", strict.URL)
	s.settings.Set("github_token", "long-lived")

	search := func(q string) (int, map[string]any) {
		var out map[string]any
		return b.call("GET", "/api/search?q="+url.QueryEscape(q), nil, &out), out
	}
	if code, out := search("https://github.com/org/app"); code != 200 || out["exact"] != "org/app" {
		t.Fatalf("refused token: %d %v", code, out)
	}
	for q, want := range map[string]string{"https://github.com/org/locked": "forbids that token", "https://github.com/org/nothing": "no repo at org/nothing"} {
		code, out := search(q)
		msg, _ := out["message"].(string)
		if code == 200 || !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
			t.Fatalf("%s: %d %v", q, code, out)
		}
	}
}
