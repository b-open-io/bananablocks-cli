package spv

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/b-open-io/bananablocks-cli/internal/api"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// blockHeaderServer serves /api/v1/block/<height> with the given merkle root and
// returns an IndexerVerifier over it — the weaker fallback path that compares
// roots against blocks fetched from the serving API.
func blockHeaderServer(t *testing.T, merkleRoot string) RootVerifier {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		json.NewEncoder(rw).Encode(map[string]any{
			"hash": "0000header", "height": 814435, "merkle_root": merkleRoot,
		})
	}))
	t.Cleanup(srv.Close)
	return NewIndexerVerifier(&api.Client{BaseURL: srv.URL, HTTP: srv.Client()})
}

// TestVerifyBEEFChecksLeafAgainstHeader verifies the proven leaf's computed
// root is compared to the fetched block header: a matching header passes, a
// tampered one fails. Deriving the subject/root/height from the fixture keeps
// the assertions honest without hardcoded transcription.
func TestVerifyBEEFChecksLeafAgainstHeader(t *testing.T) {
	raw, err := hex.DecodeString(brc62BEEF)
	if err != nil {
		t.Fatal(err)
	}
	beef, err := transaction.NewBeefFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	bump := beef.BUMPs[0]
	var subject string
	var wantRoot string
	for _, el := range bump.Path[0] {
		if el.Hash != nil && el.Txid != nil && *el.Txid {
			subject = el.Hash.String()
			root, _ := bump.ComputeRoot(el.Hash)
			wantRoot = root.String()
		}
	}
	if subject == "" {
		t.Fatal("fixture has no txid leaf")
	}

	// Correct header → valid.
	got, err := VerifyBEEF(context.Background(), blockHeaderServer(t, wantRoot), subject, raw)
	if err != nil {
		t.Fatalf("valid BEEF rejected: %v", err)
	}
	for _, r := range got {
		if !r.Valid {
			t.Fatalf("expected all results valid, got %+v", r)
		}
	}

	// Tampered header → the leaf result is invalid.
	got, err = VerifyBEEF(context.Background(), blockHeaderServer(t, strings.Repeat("00", 32)), subject, raw)
	if err != nil {
		t.Fatal(err)
	}
	anyInvalid := false
	for _, r := range got {
		if !r.Valid {
			anyInvalid = true
		}
	}
	if !anyInvalid {
		t.Fatal("tampered header root should make a leaf result invalid")
	}
}

// A valid BRC-62 BEEF (from the go-sdk test vectors) that proves one specific
// transaction. Verifying a *different* txid against it must fail rather than
// report the unrelated proofs as OK.
const brc62BEEF = "0100beef01fe636d0c0007021400fe507c0c7aa754cef1f7889d5fd395cf1f785dd7de98eed895dbedfe4e5bc70d1502ac4e164f5bc16746bb0868404292ac8318bbac3800e4aad13a014da427adce3e010b00bc4ff395efd11719b277694cface5aa50d085a0bb81f613f70313acd28cf4557010400574b2d9142b8d28b61d88e3b2c3f44d858411356b49a28a4643b6d1a6a092a5201030051a05fc84d531b5d250c23f4f886f6812f9fe3f402d61607f977b4ecd2701c19010000fd781529d58fc2523cf396a7f25440b409857e7e221766c57214b1d38c7b481f01010062f542f45ea3660f86c013ced80534cb5fd4c19d66c56e7e8c5d4bf2d40acc5e010100b121e91836fd7cd5102b654e9f72f3cf6fdbfd0b161c53a9c54b12c841126331020100000001cd4e4cac3c7b56920d1e7655e7e260d31f29d9a388d04910f1bbd72304a79029010000006b483045022100e75279a205a547c445719420aa3138bf14743e3f42618e5f86a19bde14bb95f7022064777d34776b05d816daf1699493fcdf2ef5a5ab1ad710d9c97bfb5b8f7cef3641210263e2dee22b1ddc5e11f6fab8bcd2378bdd19580d640501ea956ec0e786f93e76ffffffff013e660000000000001976a9146bfd5c7fbe21529d45803dbcf0c87dd3c71efbc288ac0000000001000100000001ac4e164f5bc16746bb0868404292ac8318bbac3800e4aad13a014da427adce3e000000006a47304402203a61a2e931612b4bda08d541cfb980885173b8dcf64a3471238ae7abcd368d6402204cbf24f04b9aa2256d8901f0ed97866603d2be8324c2bfb7a37bf8fc90edd5b441210263e2dee22b1ddc5e11f6fab8bcd2378bdd19580d640501ea956ec0e786f93e76ffffffff013c660000000000001976a9146bfd5c7fbe21529d45803dbcf0c87dd3c71efbc288ac0000000000"

// Block 170's two-transaction tree: the first non-coinbase bitcoin
// transaction, proven against the block's known merkle root.
func TestComputeTSCRootBlock170(t *testing.T) {
	root, err := ComputeTSCRoot(
		"f4184fc596403b9d638783cf57adfe4c75c605f6356fbc91338530e9831e9e16",
		1,
		[]string{"b1fea52486ce0c62bb442b530a3f0132b826c74e473d1f2c220bfa78111c5082"},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := "7dac2c5666815c17a3b36427de37bb9d2e2c5ccec3f8633eb91a4205cb4c10ff"
	if root != want {
		t.Fatalf("root = %s, want %s", root, want)
	}
}

func TestComputeTSCRootSingleTxBlock(t *testing.T) {
	// A one-transaction block: the txid IS the merkle root.
	txid := "0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098"
	root, err := ComputeTSCRoot(txid, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if root != txid {
		t.Fatalf("root = %s, want %s", root, txid)
	}
}

func TestComputeTSCRootDuplicateNode(t *testing.T) {
	// Odd trees duplicate the working hash; "*" must not error.
	if _, err := ComputeTSCRoot(
		"f4184fc596403b9d638783cf57adfe4c75c605f6356fbc91338530e9831e9e16",
		0,
		[]string{"*"},
	); err != nil {
		t.Fatal(err)
	}
}

func TestComputeTSCRootIndexOutOfRange(t *testing.T) {
	if _, err := ComputeTSCRoot(
		"f4184fc596403b9d638783cf57adfe4c75c605f6356fbc91338530e9831e9e16",
		4, // needs at least 3 levels, proof has 1
		[]string{"b1fea52486ce0c62bb442b530a3f0132b826c74e473d1f2c220bfa78111c5082"},
	); err == nil {
		t.Fatal("expected an error for an index deeper than the proof")
	}
}

// compoundBUMPBeef builds a BEEF whose single BUMP proves two txids in the
// same block: the real subject transaction and a second arbitrary txid leaf.
// Both leaves compute the same merkle root. Returns the BEEF bytes, the
// subject txid, the second leaf txid, and the shared root.
func compoundBUMPBeef(t *testing.T) (raw []byte, subject, other, root string) {
	t.Helper()
	subjectTx := transaction.NewTransaction()
	subjectTx.AddOutput(&transaction.TransactionOutput{Satoshis: 1000, LockingScript: &script.Script{}})
	a := subjectTx.TxID()

	var b chainhash.Hash
	for i := range b {
		b[i] = 0x22
	}

	yes := true
	mp := &transaction.MerklePath{
		BlockHeight: 700000,
		Path: [][]*transaction.PathElement{{
			{Offset: 0, Hash: a, Txid: &yes},
			{Offset: 1, Hash: &b, Txid: &yes},
		}},
	}
	r, err := mp.ComputeRoot(a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := mp.ComputeRoot(&b)
	if err != nil || !rb.IsEqual(r) {
		t.Fatalf("both leaves should share a root: %v vs %v", r, rb)
	}

	subjectTx.MerklePath = mp
	beef := transaction.NewBeefV2()
	if _, err := beef.MergeTransaction(subjectTx); err != nil {
		t.Fatal(err)
	}
	raw, err = beef.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return raw, a.String(), b.String(), r.String()
}

// TestVerifyBEEFCompoundBUMP is the plan-002 regression: a BUMP with two txid
// leaves must have BOTH verified against the header, not one representative.
// The old one-leaf-per-BUMP code produced a single result row and could let a
// good leaf mask a bad one; this asserts a row per leaf and that a wrong header
// invalidates every leaf.
func TestVerifyBEEFCompoundBUMP(t *testing.T) {
	raw, subject, other, root := compoundBUMPBeef(t)

	// Correct header → both leaves verified and valid.
	got, err := VerifyBEEF(context.Background(), blockHeaderServer(t, root), subject, raw)
	if err != nil {
		t.Fatalf("compound BEEF rejected: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range got {
		seen[r.Txid] = r.Valid
	}
	if !seen[subject] || !seen[other] {
		t.Fatalf("expected a verified row for BOTH leaves, got %v", seen)
	}

	// Wrong header → every leaf in the BUMP is reported invalid.
	got, err = VerifyBEEF(context.Background(), blockHeaderServer(t, strings.Repeat("00", 32)), subject, raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range got {
		if r.Valid {
			t.Fatalf("wrong header must invalidate every leaf, but %s is valid", r.Txid)
		}
	}
}

// TestVerifyBEEFRejectsUnrelatedTxid is the core P1 guard: a valid BEEF that
// does not contain the requested transaction must fail before any header
// fetch, rather than reporting the unrelated proofs as valid. A nil client
// proves no network call is reached.
func TestVerifyBEEFRejectsUnrelatedTxid(t *testing.T) {
	raw, err := hex.DecodeString(brc62BEEF)
	if err != nil {
		t.Fatal(err)
	}
	unrelated := "0000000000000000000000000000000000000000000000000000000000000001"
	_, err = VerifyBEEF(context.Background(), nil, unrelated, raw)
	if err == nil {
		t.Fatal("expected verification to fail for a txid absent from the BEEF")
	}
	if !strings.Contains(err.Error(), "does not contain") {
		t.Fatalf("error should explain the tx is absent, got: %v", err)
	}
}

// TestVerifyBEEFRejectsGarbage covers unparsable BEEF bytes.
func TestVerifyBEEFRejectsGarbage(t *testing.T) {
	if _, err := VerifyBEEF(context.Background(), nil, "ab", []byte{0x00, 0x01, 0x02}); err == nil {
		t.Fatal("expected an error parsing non-BEEF bytes")
	}
}

// TestIndexerVerifierMissingRootInconclusive checks that when the fallback
// block response carries no merkle_root, the verdict is ConfUnknown
// (inconclusive), not ConfInvalid (a fraud accusation).
func TestIndexerVerifierMissingRootInconclusive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		json.NewEncoder(rw).Encode(map[string]any{"hash": "h", "height": 100}) // merkle_root omitted
	}))
	t.Cleanup(srv.Close)
	v := NewIndexerVerifier(&api.Client{BaseURL: srv.URL, HTTP: srv.Client()})
	got, err := v.ConfirmRoots(context.Background(), []RootAtHeight{{Root: "aa", Height: 100}})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].State != ConfUnknown {
		t.Fatalf("missing merkle_root should be ConfUnknown, got %v", got[0].State)
	}
}

func TestVerifyTSCRejectsNonRootTarget(t *testing.T) {
	_, err := VerifyTSC(context.Background(), nil, nil, strings.Repeat("ab", 32), &TSCProof{TargetType: "hash", Target: "00"})
	if err == nil || !strings.Contains(err.Error(), "not a merkle root") {
		t.Fatalf("got %v", err)
	}
}

// tscServer fakes the routes VerifyTSC's block lookup may touch for a
// single-transaction block (txid == merkle root, empty path). txRoute answers
// /api/v1/tx/<txid>; hashProof, when false, makes the hash-target proof 404.
func tscServer(t *testing.T, txid, blockHash string, hashProof bool, txRoute http.HandlerFunc) *api.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/tx/" + txid:
			txRoute(w, r)
		case "/api/v1/tx/" + txid + "/proof":
			if !hashProof {
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"error":"Transaction not confirmed"}`)
				return
			}
			if r.URL.Query().Get("targetType") != "hash" {
				t.Errorf("proof fetched with %q, want targetType=hash", r.URL.RawQuery)
			}
			json.NewEncoder(w).Encode(map[string]any{"index": 0, "txOrId": txid, "targetType": "hash", "target": blockHash, "nodes": []string{}})
		case "/api/v1/block/" + blockHash:
			json.NewEncoder(w).Encode(map[string]any{"hash": blockHash, "height": 814435, "merkle_root": txid})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &api.Client{BaseURL: srv.URL, HTTP: srv.Client()}
}

// recordingVerifier confirms every root and records the heights it was asked.
type recordingVerifier struct{ heights []uint32 }

func (v *recordingVerifier) ConfirmRoots(_ context.Context, roots []RootAtHeight) ([]ConfirmedRoot, error) {
	out := make([]ConfirmedRoot, len(roots))
	for i, r := range roots {
		v.heights = append(v.heights, r.Height)
		out[i] = ConfirmedRoot{RootAtHeight: r, HeaderRoot: r.Root, State: ConfConfirmed}
	}
	return out, nil
}

// VerifyTSC finds the block through the proof route, so neither a decoded-tx
// JSON that could not read the block placement (confirmation_unknown) nor one
// refused for size (413) stops a mined transaction from verifying, and an
// unmined one still reports "not mined".
func TestVerifyTSCBlockLookup(t *testing.T) {
	txid := "0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098"
	blockHash := strings.Repeat("00", 4) + strings.Repeat("ab", 28)
	proof := &TSCProof{Index: 0, TxOrID: txid, Target: txid, Nodes: []string{}}

	cases := []struct {
		name      string
		hashProof bool
		txRoute   http.HandlerFunc
		wantErr   string
	}{
		{"confirmation_unknown", true, func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"txid":"`+txid+`","confirmed":false,"confirmation_unknown":true,"partial":true}`)
		}, ""},
		{"decoded view 413", true, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			io.WriteString(w, `{"error":"transaction too large","summary":{"txid":"`+txid+`","confirmed":true,"block_hash":"`+blockHash+`","block_height":814435}}`)
		}, ""},
		{"not mined", false, func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"txid":"`+txid+`","confirmed":false}`)
		}, "not mined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tscServer(t, txid, blockHash, tc.hashProof, tc.txRoute)
			v := &recordingVerifier{}
			res, err := VerifyTSC(context.Background(), c, v, txid, proof)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.State != ConfConfirmed || res.BlockHeight != 814435 || len(v.heights) != 1 || v.heights[0] != 814435 {
				t.Fatalf("result %+v, verifier heights %v", res, v.heights)
			}
		})
	}
}

// A hash-target proof whose path differs from the merkleRoot one was fetched
// across a reorg: its block is not the proof's, so VerifyTSC refuses.
func TestVerifyTSCProofChangedBetweenFetches(t *testing.T) {
	txid := "0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098"
	c := tscServer(t, txid, strings.Repeat("cd", 32), true, nil)
	proof := &TSCProof{Index: 0, Target: "", Nodes: []string{"*"}}
	_, err := VerifyTSC(context.Background(), c, &recordingVerifier{}, txid, proof)
	if err == nil || !strings.Contains(err.Error(), "changed between fetches") {
		t.Fatalf("err = %v", err)
	}
}

// tscRoutes serves a fixed handler per path (anything else 404s), for the
// error arms of VerifyTSC's block lookup.
func tscRoutes(t *testing.T, routes map[string]http.HandlerFunc) *api.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return &api.Client{BaseURL: srv.URL, HTTP: srv.Client()}
}

func TestVerifyTSCBlockLookupErrors(t *testing.T) {
	txid := "0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098"
	blockHash := strings.Repeat("00", 4) + strings.Repeat("ab", 28)
	proof := &TSCProof{Index: 0, TxOrID: txid, Target: txid, Nodes: []string{}}
	proofRoute := "/api/v1/tx/" + txid + "/proof"
	blockRoute := "/api/v1/block/" + blockHash
	hashProof := func(targetType string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"index": 0, "txOrId": txid, "targetType": targetType, "target": blockHash, "nodes": []string{}})
		}
	}
	block := func(hash string, height int64) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"hash": hash, "height": height, "merkle_root": txid})
		}
	}

	t.Run("retryable 503 is not 'not mined'", func(t *testing.T) {
		c := tscRoutes(t, map[string]http.HandlerFunc{proofRoute: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":"Transaction index temporarily unavailable"}`)
		}})
		_, err := VerifyTSC(context.Background(), c, &recordingVerifier{}, txid, proof)
		var apiErr *api.Error
		if err == nil || strings.Contains(err.Error(), "not mined") || !errors.As(err, &apiErr) || apiErr.Status != http.StatusServiceUnavailable {
			t.Fatalf("err = %v, want the 503 passed on", err)
		}
	})
	t.Run("hash-target proof answers a merkleRoot target", func(t *testing.T) {
		c := tscRoutes(t, map[string]http.HandlerFunc{proofRoute: hashProof("merkleRoot"), blockRoute: block(blockHash, 814435)})
		_, err := VerifyTSC(context.Background(), c, &recordingVerifier{}, txid, proof)
		if err == nil || !strings.Contains(err.Error(), "its target is a merkleRoot") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("block route answers a different hash", func(t *testing.T) {
		other := strings.Repeat("cd", 32)
		c := tscRoutes(t, map[string]http.HandlerFunc{proofRoute: hashProof("hash"), blockRoute: block(other, 814435)})
		_, err := VerifyTSC(context.Background(), c, &recordingVerifier{}, txid, proof)
		if err == nil || !strings.Contains(err.Error(), "the server answered block "+other) {
			t.Fatalf("err = %v", err)
		}
	})
	for _, h := range []int64{4294967296 + 170, -1} {
		t.Run(fmt.Sprintf("out-of-range height %d", h), func(t *testing.T) {
			c := tscRoutes(t, map[string]http.HandlerFunc{proofRoute: hashProof("hash"), blockRoute: block(blockHash, h)})
			v := &recordingVerifier{}
			_, err := VerifyTSC(context.Background(), c, v, txid, proof)
			if err == nil || !strings.Contains(err.Error(), "out-of-range block height") {
				t.Fatalf("err = %v", err)
			}
			if len(v.heights) != 0 {
				t.Fatalf("verifier was asked heights %v", v.heights)
			}
		})
	}
}
