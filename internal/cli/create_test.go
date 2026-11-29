package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCreateWorkflow(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CCHP_CONFIG_DIR", filepath.Join(dir, "config"))
	t.Setenv("CCHP_CACHE_DIR", filepath.Join(dir, "cache"))
	t.Setenv("CCHP_TOKEN_FILE", "")
	t.Setenv("CCHP_TOKEN", "cch_auth_live_TESTPREFIX_secretpart123")
	var submits, polls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/create/models":
			fmt.Fprint(w, `{"items":[{"id":"hidden","available":false,"type":"image"},{"id":"paint","available":true,"type":"image"}]}`)
		case "/api/account/create/attachments":
			f, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer func() { _ = f.Close() }()
			b, _ := io.ReadAll(f)
			if string(b) != "reference bytes" {
				t.Errorf("upload %q", b)
			}
			w.WriteHeader(201)
			fmt.Fprint(w, `{"id":"attachment-1"}`)
		case "/api/account/create/turns":
			submits++
			var req createRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			if req.Model != "paint" || req.Params["count"] != float64(2) || len(req.Inputs) != 1 || req.Inputs[0].AttachmentID != "attachment-1" || r.Header.Get("Idempotency-Key") == "" {
				t.Errorf("unexpected submission %+v", req)
			}
			w.WriteHeader(202)
			fmt.Fprint(w, `{"turn":{"id":"turn-1","estimateP90Ms":9000}}`)
		case "/api/account/create/turns/turn-1":
			polls++
			state := "running"
			if polls > 1 {
				state = "succeeded"
			}
			fmt.Fprintf(w, `{"id":"turn-1","state":%q,"task":{"id":"task-1"}}`, state)
		case "/api/account/create/turns/failed":
			fmt.Fprint(w, `{"sessionId":"session","keyMode":"own","keyId":"own-key","state":"failed","error":{"retryable":true},"prompt":"again","model":"paint","params":{"count":2},"inputs":[{"kind":"attachment","attachmentId":"attachment-1","mime":"image/png"}]}`)
		case "/api/account/create/turns/blocked":
			fmt.Fprint(w, `{"state":"failed","error":{"retryable":false}}`)
		case "/api/account/create/sessions":
			fmt.Fprint(w, `{"items":[{"id":"session-1"}],"nextCursor":null}`)
		case "/api/account/tasks/task-1":
			fmt.Fprint(w, `{"id":"task-1","files":[{"id":"file-1"}]}`)
		case "/api/account/tasks/task-1/files/file-1/download":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "\x89PNG\x00\xff")
		case "/api/admin/whoami":
			fmt.Fprint(w, `{"organization_id":"org-1"}`)
		case "/api/account/me":
			fmt.Fprint(w, `{}`)
		default:
			if strings.HasSuffix(r.URL.Path, "/llm-tokens") {
				var body struct {
					AllowedModels       []string
					ExpiresAt           time.Time
					BrowserLoginEnabled bool
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				ttl := time.Until(body.ExpiresAt)
				if len(body.AllowedModels) != 1 || body.AllowedModels[0] != "paint" || ttl < 14*time.Minute || ttl > 15*time.Minute || body.BrowserLoginEnabled {
					t.Errorf("unexpected token scope %+v", body)
				}
				fmt.Fprint(w, `{"plaintext":"test-secret-value","token":{"id":"key-1"}}`)
				return
			}
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("CCHP_BASE_URL", srv.URL)
	run := func(wantOK bool, args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		code := Run(append([]string{"create"}, args...), IO{Out: &out, Err: &stderr, In: strings.NewReader("")}, BuildInfo{})
		if (code == 0) != wantOK {
			t.Fatalf("%s: exit %d %s %s", args, code, out.String(), stderr.String())
		}
		return out.String()
	}
	file := filepath.Join(dir, "test.png")
	if err := os.WriteFile(file, []byte("reference bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if out := run(true, "generate", "portrait", "--params", `{"count":2}`, "--reference", file, "--allow-write"); !strings.Contains(out, "9000") {
		t.Fatal(out)
	}
	if out := run(true, "wait", "turn-1", "--poll", "1ms"); !strings.Contains(out, "task-1") {
		t.Fatal(out)
	}
	if out := run(true, "history"); !strings.Contains(out, "session-1") {
		t.Fatal(out)
	}
	if out := run(true, "task", "task-1"); !strings.Contains(out, "file-1") {
		t.Fatal(out)
	}
	output := filepath.Join(dir, "result.png")
	run(true, "task-file", "task-1", "file-1", "--output", output)
	if b, err := os.ReadFile(output); err != nil || string(b) != "\x89PNG\x00\xff" {
		t.Fatalf("download %x, %v", b, err)
	}
	run(true, "retry", "failed", "--allow-write")
	run(false, "retry", "blocked", "--allow-write")
	if submits != 2 || polls != 2 {
		t.Fatalf("%d submits, %d polls", submits, polls)
	}
	secret := filepath.Join(dir, "key.json")
	out := run(true, "token", "--model", "paint", "--allow-write", "--confirm", "createLLMToken", "--secret-out", secret)
	b, err := os.ReadFile(secret)
	if err != nil || !bytes.Contains(b, []byte("test-secret-value")) || strings.Contains(out, "test-secret-value") {
		t.Fatalf("secret export failed: %v", err)
	}
}
