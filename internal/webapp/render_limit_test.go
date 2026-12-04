package webapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandleRenderAndVersionRejectOversizedFilesWith413(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	big := bytes.Repeat([]byte("a"), maxRenderBytes+64)
	sum := sha256.Sum256(big)
	sha := hex.EncodeToString(sum[:])

	// Upload the >2 MiB markdown file via upload/content.
	req, err := http.NewRequest(http.MethodPut, ts.URL+"/api/p/"+p.ID+"/upload/content?path=huge.md", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload huge.md: %d", resp.StatusCode)
	}

	// Live /render must reject with 413 JSON (not buffered OOM).
	rResp, err := http.Get(ts.URL + "/api/p/" + p.ID + "/render?path=huge.md")
	if err != nil {
		t.Fatal(err)
	}
	defer rResp.Body.Close()
	if rResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("GET /render huge.md = %d, want 413", rResp.StatusCode)
	}
	var errBody map[string]any
	if err := json.NewDecoder(rResp.Body).Decode(&errBody); err != nil {
		t.Fatalf("decode 413 json: %v", err)
	}
	if !strings.Contains(errBody["error"].(string), "too large") {
		t.Fatalf("unexpected 413 body: %v", errBody)
	}

	// Historical /render?sha=... must also reject with 413 and report the actual blob size.
	vResp, err := http.Get(ts.URL + "/api/p/" + p.ID + "/render?path=huge.md&sha=" + sha)
	if err != nil {
		t.Fatal(err)
	}
	defer vResp.Body.Close()
	if vResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("GET /render?sha=... huge.md = %d, want 413", vResp.StatusCode)
	}
	var verBody map[string]any
	if err := json.NewDecoder(vResp.Body).Decode(&verBody); err != nil {
		t.Fatalf("decode version 413 json: %v", err)
	}
	if errMsg, _ := verBody["error"].(string); !strings.Contains(errMsg, "too large") {
		t.Fatalf("unexpected version 413 body: %v", verBody)
	}
	if verBody["size"] != float64(len(big)) {
		t.Fatalf("version 413 size = %v, want %d", verBody["size"], len(big))
	}
	if verBody["limit"] != float64(maxRenderBytes) {
		t.Fatalf("version 413 limit = %v, want %d", verBody["limit"], maxRenderBytes)
	}
}
