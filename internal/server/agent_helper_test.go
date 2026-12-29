package server

import (
	"net"
	"net/url"
	"testing"

	"github.com/AC3Labs/RepoDepot/internal/agent"
)

// serveAgent runs a real agent the way the service does: TLS and plain.
func serveAgent(t *testing.T, ag *agent.Agent) *url.URL {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go ag.Serve(l)
	t.Cleanup(func() { l.Close() })
	return &url.URL{Scheme: "https", Host: l.Addr().String()}
}
