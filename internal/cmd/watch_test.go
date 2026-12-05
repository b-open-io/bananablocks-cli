package cmd

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWSOrigin(t *testing.T) {
	cases := map[string]string{
		"https://bananablocks.com":      "https://bananablocks.com",
		"https://test.bananablocks.com": "https://test.bananablocks.com",
		"https://WWW.bananablocks.com":  "https://www.bananablocks.com",
		"http://10.0.0.5:8080":          "https://bananablocks.com",
		"http://localhost:8081":         "https://bananablocks.com",
		"https://bananablocks.com:8443": "https://bananablocks.com",
	}
	for in, want := range cases {
		if got := wsOrigin(in); got != want {
			t.Errorf("wsOrigin(%q) = %q, want %q", in, got, want)
		}
	}
}

// runWatch runs `bb --host host watch <args>` under a deadline, so a watch
// loop that never exits fails the test instead of hanging it.
func runWatch(t *testing.T, host string, args ...string) (string, error) {
	t.Helper()
	resetFlags(rootCmd)
	t.Cleanup(func() { resetFlags(rootCmd) })
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	// cobra hands ExecuteContext's context to a subcommand only while the
	// subcommand has none, and an earlier `watch` run in this package leaves
	// watchCmd holding context.Background(): set the deadline on watchCmd
	// itself so it actually bounds the loop.
	watchCmd.SetContext(ctx)
	t.Cleanup(func() { watchCmd.SetContext(context.Background()) })
	var out, errb bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&errb)
	rootCmd.SetArgs(append([]string{"--host", host, "watch"}, args...))
	err := rootCmd.ExecuteContext(ctx)
	if ctx.Err() != nil {
		t.Fatalf("watch did not exit before the deadline (stderr %q)", errb.String())
	}
	return out.String(), err
}

// A 403 on the handshake is the server refusing the Origin; retrying sends the
// same one, so watch must stop after one attempt with an actionable error.
func TestWatchOriginRejectedIsFatal(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "Forbidden", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	_, err := runWatch(t, srv.URL)
	if err == nil || !strings.Contains(err.Error(), "rejected the WebSocket Origin (403)") {
		t.Fatalf("err = %v", err)
	}
	if n := attempts.Load(); n != 1 {
		t.Fatalf("%d handshake attempts, want 1", n)
	}
}

// A self-hosted or IP host serves the same fixed allowlist as production, so
// watch must send an allowlisted Origin rather than the host's own.
func TestWatchSendsAllowlistedOrigin(t *testing.T) {
	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		return r.Header.Get("Origin") == "https://bananablocks.com"
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil { // subscribe:blocks
			return
		}
		conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"block","height":1}`))
		conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	}))
	t.Cleanup(srv.Close)
	out, _ := runWatch(t, srv.URL, "--no-reconnect")
	if !strings.Contains(out, `"height":1`) {
		t.Fatalf("no event received; stdout %q", out)
	}
}
