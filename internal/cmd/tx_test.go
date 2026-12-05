package cmd

import (
	"bytes"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/b-open-io/bananablocks-cli/internal/api"
	"github.com/b-open-io/bananablocks-cli/internal/spv"
)

// TestInvalidDetail checks that a locally-decided INVALID (proof-internal
// inconsistency or a failed transitive ancestor) does not cite "block 0" or
// attribute the verdict to a header service that was never consulted; only a
// chain-checked leaf names the block and source.
func TestInvalidDetail(t *testing.T) {
	const source = "an independent header service (https://example)"

	// TSC target mismatch: BlockHeight 0, HeaderRoot = claimed target.
	got := invalidDetail(&spv.Result{ComputedRoot: "abc", HeaderRoot: "def"}, source)
	if strings.Contains(got, "block 0") || strings.Contains(got, source) {
		t.Errorf("target-mismatch detail should not cite block 0 or the source: %q", got)
	}
	if !strings.Contains(got, "target") || !strings.Contains(got, "abc") {
		t.Errorf("target-mismatch detail should compare target and computed root: %q", got)
	}

	// Transitive subject: BlockHeight 0, no HeaderRoot.
	got = invalidDetail(&spv.Result{Txid: "tx1", ComputedRoot: "(no direct merkle path; proven via linked ancestors)"}, source)
	if strings.Contains(got, "block 0") {
		t.Errorf("transitive detail should not cite block 0: %q", got)
	}
	if !strings.Contains(got, "ancestor") {
		t.Errorf("transitive detail should mention linked ancestors: %q", got)
	}

	// Chain-checked leaf: real height → names block and source.
	got = invalidDetail(&spv.Result{Txid: "tx2", ComputedRoot: "abc", BlockHeight: 170}, source)
	if !strings.Contains(got, "block 170") || !strings.Contains(got, source) {
		t.Errorf("chain-checked detail should cite the real block and source: %q", got)
	}
}

func TestUnverifiedDetail(t *testing.T) {
	const source = "an independent header service (https://example)"
	if got := unverifiedDetail(&spv.Result{Txid: "tx1"}, source); strings.Contains(got, "block 0") {
		t.Errorf("transitive unverified detail should not cite block 0: %q", got)
	}
	if got := unverifiedDetail(&spv.Result{BlockHeight: 999}, source); !strings.Contains(got, "999") {
		t.Errorf("chain-checked unverified detail should cite the block: %q", got)
	}
}

// TestHeadersConfigError checks that an unknown chain surfaces a clean config
// error instead of silently downgrading, while --no-headers and a known chain
// are both fine.
func TestHeadersConfigError(t *testing.T) {
	defer func(chain, url string, no bool) {
		flagChain, flagHeadersURL, flagNoHeaders = chain, url, no
	}(flagChain, flagHeadersURL, flagNoHeaders)
	t.Setenv("BB_HEADERS_URL", "")

	flagHeadersURL, flagNoHeaders = "", false

	flagChain = "regtest"
	if err := headersConfigError(); err == nil {
		t.Error("an unknown chain with no --headers-url should error, not downgrade")
	}

	flagChain, flagNoHeaders = "regtest", true
	if err := headersConfigError(); err != nil {
		t.Errorf("--no-headers should make an unknown chain fine, got %v", err)
	}

	flagChain, flagNoHeaders = "main", false
	if err := headersConfigError(); err != nil {
		t.Errorf("a known chain should have a default header service, got %v", err)
	}
}

// TestVerifyRejectedWithHex checks that --verify combined with --hex is
// rejected up front, since --hex returns raw hex before any verification would
// run (the combination would otherwise silently do nothing).
func TestVerifyRejectedWithHex(t *testing.T) {
	defer func(h, v bool) { txHex, txVerify = h, v }(txHex, txVerify)
	txHex, txVerify = true, true
	err := txCmd.RunE(txCmd, []string{strings.Repeat("ab", 32)})
	if err == nil || !strings.Contains(err.Error(), "--verify cannot be combined with --hex") {
		t.Fatalf("want hex+verify rejection, got %v", err)
	}
}

// slowBinServer answers /bin with its headers at once and then trickles body
// out over roughly 3x timeout, so a whole-request timeout would cut it off.
func slowBinServer(t *testing.T, body []byte, timeout time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/bin") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		fl.Flush()
		const chunks = 6
		step := (len(body) + chunks - 1) / chunks
		for i := 0; i < len(body); i += step {
			time.Sleep(timeout / 2)
			w.Write(body[i:min(i+step, len(body))])
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A paid oversized raw download can take longer than --timeout; --bin must
// stream it, letting --timeout bound only the wait for response headers.
func TestTxBinStreamsPastTimeout(t *testing.T) {
	txid := strings.Repeat("ab", 32)
	body := bytes.Repeat([]byte{0x01, 0x02, 0xfe, 0xff}, 4096)
	const timeout = 150 * time.Millisecond

	t.Run("to file", func(t *testing.T) {
		srv := slowBinServer(t, body, timeout)
		out := filepath.Join(t.TempDir(), "tx.bin")
		if _, errOut, err := runBB(t, srv.URL, "--timeout", timeout.String(), "tx", txid, "--bin", "-o", out); err != nil {
			t.Fatalf("%v (stderr %q)", err, errOut)
		}
		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("file has %d bytes, want the %d served", len(got), len(body))
		}
	})
	t.Run("to stdout as hex", func(t *testing.T) {
		srv := slowBinServer(t, body, timeout)
		stdout, errOut, err := runBB(t, srv.URL, "--timeout", timeout.String(), "tx", txid, "--bin")
		if err != nil {
			t.Fatalf("%v (stderr %q)", err, errOut)
		}
		if want := hex.EncodeToString(body) + "\n"; stdout != want {
			t.Fatalf("stdout is %d chars, want %d (hex plus newline)", len(stdout), len(want))
		}
	})
}

func TestBinErrHint(t *testing.T) {
	busy := &api.Error{Status: http.StatusTooManyRequests, Message: "busy", Header: http.Header{"Retry-After": {"30"}}}
	if got := binErrHint(busy).Error(); !strings.Contains(got, "retry in 30s") {
		t.Fatalf("429 hint = %q", got)
	}
	tooLarge := &api.Error{Status: http.StatusRequestEntityTooLarge, Message: "too large"}
	if got := binErrHint(tooLarge).Error(); !strings.Contains(got, "pro/enterprise") {
		t.Fatalf("413 hint = %q", got)
	}
	plain := &api.Error{Status: http.StatusNotFound, Message: "nope"}
	if got := binErrHint(plain); got != error(plain) {
		t.Fatalf("404 changed: %v", got)
	}
}

// The server never serves /bin past 256 MiB, so an over-long (here chunked,
// no Content-Length) body is a hostile or broken host: --bin must fail, and a
// failed -o download must leave the existing destination untouched.
func TestTxBinCapsBody(t *testing.T) {
	old := binMaxBytes
	binMaxBytes = 1024
	t.Cleanup(func() { binMaxBytes = old })
	txid := strings.Repeat("ab", 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fl := w.(http.Flusher)
		for i := 0; i < 5; i++ { // 1025 bytes in flushed chunks
			w.Write(bytes.Repeat([]byte{0x01}, 205))
			fl.Flush()
		}
	}))
	t.Cleanup(srv.Close)

	t.Run("to file", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "tx.bin")
		if err := os.WriteFile(out, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := runBB(t, srv.URL, "tx", txid, "--bin", "-o", out)
		if err == nil || !strings.Contains(err.Error(), "exceeds 1024 bytes") {
			t.Fatalf("err = %v", err)
		}
		if got, _ := os.ReadFile(out); string(got) != "keep" {
			t.Fatalf("destination changed to %d bytes", len(got))
		}
	})
	t.Run("to stdout", func(t *testing.T) {
		_, _, err := runBB(t, srv.URL, "tx", txid, "--bin")
		if err == nil || !strings.Contains(err.Error(), "exceeds 1024 bytes") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("exactly the cap is fine", func(t *testing.T) {
		binMaxBytes = 1025
		out := filepath.Join(t.TempDir(), "tx.bin")
		if _, _, err := runBB(t, srv.URL, "tx", txid, "--bin", "-o", out); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(out); len(got) != 1025 {
			t.Fatalf("wrote %d bytes, want 1025", len(got))
		}
	})
}
