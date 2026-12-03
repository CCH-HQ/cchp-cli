package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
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

	type receivedTurn struct {
		isMultipart bool
		req         createRequest
		files       map[string][]byte
		fileTypes   map[string]string
		fileNames   map[string]string
		idem        string
	}
	var received []receivedTurn
	var polls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/attachments") {
			t.Errorf("unexpected legacy attachment endpoint call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case "/api/account/create/models":
			fmt.Fprint(w, `{"items":[{"id":"hidden","available":false,"type":"image"},{"id":"paint","available":true,"type":"image"},{"id":"reel","available":true,"type":"video"}]}`)
		case "/api/account/create/turns":
			rec := receivedTurn{
				files:     map[string][]byte{},
				fileTypes: map[string]string{},
				fileNames: map[string]string{},
				idem:      r.Header.Get("Idempotency-Key"),
			}
			ct := r.Header.Get("Content-Type")
			if strings.HasPrefix(ct, "multipart/form-data") {
				rec.isMultipart = true
				_, params, err := mime.ParseMediaType(ct)
				if err != nil {
					t.Errorf("parse multipart header: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mr := multipart.NewReader(r.Body, params["boundary"])
				for {
					p, err := mr.NextPart()
					if errors.Is(err, io.EOF) {
						break
					}
					if err != nil {
						t.Errorf("NextPart: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					b, _ := io.ReadAll(p)
					if p.FormName() == "payload" {
						if err := json.Unmarshal(b, &rec.req); err != nil {
							t.Errorf("decode payload: %v", err)
						}
					} else {
						rec.files[p.FormName()] = b
						rec.fileTypes[p.FormName()] = p.Header.Get("Content-Type")
						rec.fileNames[p.FormName()] = p.FileName()
					}
					_ = p.Close()
				}
			} else {
				if err := json.NewDecoder(r.Body).Decode(&rec.req); err != nil {
					t.Errorf("decode json turn: %v", err)
				}
			}
			if rec.idem == "" {
				t.Errorf("missing Idempotency-Key")
			}
			received = append(received, rec)
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"turn":{"id":"turn-1","estimateP90Ms":9000}}`)
		case "/api/account/create/turns/turn-1":
			polls++
			state := "running"
			if polls > 1 {
				state = "succeeded"
			}
			fmt.Fprintf(w, `{"id":"turn-1","state":%q,"task":{"id":"task-1"}}`, state)
		case "/api/account/create/turns/failed-json":
			fmt.Fprint(w, `{"sessionId":"session-1","keyMode":"own","keyId":"own-key","state":"failed","error":{"retryable":true},"prompt":"retry json","model":"paint","params":{"count":2},"inputs":[{"kind":"result","mediaKind":"image","role":"reference","mime":"image/png","previewUrl":"/preview","taskId":"task-0","fileId":"file-0","url":null},{"kind":"url","mediaKind":"video","role":"reference","mime":"","previewUrl":null,"taskId":null,"fileId":null,"url":"https://cdn.example.com/clip"}]}`)
		case "/api/account/create/turns/failed-upload":
			fmt.Fprint(w, `{"sessionId":"session-2","keyMode":"default","keyId":null,"state":"failed","error":{"retryable":true},"prompt":"retry upload","model":"reel","params":{"durationSeconds":5},"inputs":[{"kind":"upload","mediaKind":"image","role":"first_frame","mime":"image/png","previewUrl":null,"taskId":null,"fileId":null,"url":null},{"kind":"result","mediaKind":"image","role":"last_frame","mime":"image/png","previewUrl":"/preview","taskId":"task-9","fileId":"file-9","url":null}]}`)
		case "/api/account/create/turns/blocked":
			fmt.Fprint(w, `{"state":"failed","error":{"retryable":false}}`)
		case "/api/account/create/sessions":
			fmt.Fprint(w, `{"items":[{"id":"session-1"}],"nextCursor":null}`)
		case "/api/account/tasks/task-1":
			fmt.Fprint(w, `{"id":"task-1","files":[{"id":"file-1"}]}`)
		case "/api/account/tasks/task-1/files/file-1/download":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "\x89PNG\x00\xff")
		case "/api/account/whoami":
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
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("CCHP_BASE_URL", srv.URL)

	runRaw := func(args ...string) (int, string, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code := Run(args, IO{Out: &out, Err: &stderr, In: strings.NewReader("")}, BuildInfo{})
		return code, out.String(), stderr.String()
	}
	run := func(wantOK bool, args ...string) string {
		t.Helper()
		code, stdout, stderr := runRaw(append([]string{"create"}, args...)...)
		if (code == 0) != wantOK {
			t.Fatalf("%s: exit %d stdout=%s stderr=%s", args, code, stdout, stderr)
		}
		return stdout + stderr
	}

	// Legacy upload/download-attachment commands and --attachment flag must not exist.
	for _, removed := range [][]string{
		{"upload"},
		{"download-attachment", "att-1"},
		{"generate", "hi", "--attachment", "att-1", "--allow-write"},
	} {
		code, _, _ := runRaw(append([]string{"create"}, removed...)...)
		if code == 0 {
			t.Fatalf("removed command/flag %v unexpectedly succeeded", removed)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\nreference-image-bytes")
	file := filepath.Join(dir, "test.png")
	if err := os.WriteFile(file, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Direct multipart generate with --reference + --reference-url + --reference-video-url + --result.
	out := run(true, "generate", "portrait",
		"--params", `{"count":2}`,
		"--reference", file,
		"--reference-url", "https://cdn.example.com/style.png",
		"--reference-video-url", "https://cdn.example.com/motion",
		"--result", "task-0:file-0",
		"--allow-write")
	if !strings.Contains(out, "9000") {
		t.Fatal(out)
	}
	if len(received) != 1 {
		t.Fatalf("got %d submissions, want 1", len(received))
	}
	sub := received[0]
	if !sub.isMultipart || sub.req.Model != "paint" || sub.req.Params["count"] != float64(2) {
		t.Fatalf("unexpected multipart submit: %+v", sub)
	}
	if len(sub.req.Inputs) != 4 ||
		sub.req.Inputs[0] != (createInput{Kind: "upload", FileField: "file_0"}) ||
		sub.req.Inputs[1] != (createInput{Kind: "url", URL: "https://cdn.example.com/style.png"}) ||
		sub.req.Inputs[2] != (createInput{Kind: "url", URL: "https://cdn.example.com/motion", MediaKind: "video"}) ||
		sub.req.Inputs[3] != (createInput{Kind: "result", TaskID: "task-0", FileID: "file-0"}) {
		t.Fatalf("unexpected inputs: %+v", sub.req.Inputs)
	}
	if string(sub.files["file_0"]) != string(pngBytes) || sub.fileTypes["file_0"] != "image/png" || sub.fileNames["file_0"] != "test.png" {
		t.Fatalf("unexpected file part: bytes=%q type=%q name=%q", sub.files["file_0"], sub.fileTypes["file_0"], sub.fileNames["file_0"])
	}

	// 2. Pure JSON generate with --reference-url video extension auto-detection.
	run(true, "generate", "animate", "--type", "video", "--reference-url", "https://cdn.example.com/ref.mp4", "--allow-write")
	if len(received) != 2 {
		t.Fatalf("got %d submissions, want 2", len(received))
	}
	sub2 := received[1]
	if sub2.isMultipart || sub2.req.Model != "reel" || len(sub2.req.Inputs) != 1 ||
		sub2.req.Inputs[0] != (createInput{Kind: "url", URL: "https://cdn.example.com/ref.mp4", MediaKind: "video"}) {
		t.Fatalf("unexpected url submit: %+v", sub2)
	}

	// 3. Local validation failures do not hit the server.
	beforeCount := len(received)
	run(false, "generate", "bad url", "--model", "paint", "--reference-url", "http://insecure.example.com/a.png", "--allow-write")
	run(false, "generate", "bad userinfo", "--model", "paint", "--reference-url", "https://user:pass@example.com/a.png", "--allow-write")
	run(false, "generate", "missing file", "--model", "paint", "--reference", filepath.Join(dir, "nope.png"), "--allow-write")
	run(false, "generate", "bad result", "--model", "paint", "--result", "onlytaskid", "--allow-write")
	if len(received) != beforeCount {
		t.Fatalf("validation failures hit server (%d -> %d)", beforeCount, len(received))
	}

	// 4. Offline --dry-run with local --reference succeeds without hitting the server.
	dryOut := run(true, "generate", "dry preview", "--model", "paint", "--reference", file, "--dry-run", "--json")
	if len(received) != beforeCount {
		t.Fatalf("dry-run hit server")
	}
	if !strings.Contains(dryOut, `"fileField":"file_0"`) || !strings.Contains(dryOut, fmt.Sprintf("file_0=test.png (%d bytes)", len(pngBytes))) {
		t.Fatalf("unexpected dry-run output: %s", dryOut)
	}

	// 5. Low-level `create submit` sends direct multipart with --body-file + --form-file.
	bodyPath := filepath.Join(dir, "submit.json")
	if err := os.WriteFile(bodyPath, []byte(`{"model":"paint","key":"default","prompt":"direct","inputs":[{"kind":"upload","fileField":"frame_a","role":"first_frame"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run(true, "submit", "--body-file", bodyPath, "--form-file", "frame_a="+file, "--allow-write")
	if len(received) != 3 {
		t.Fatalf("got %d submissions, want 3", len(received))
	}
	sub3 := received[2]
	if !sub3.isMultipart || len(sub3.req.Inputs) != 1 || sub3.req.Inputs[0] != (createInput{Kind: "upload", FileField: "frame_a", Role: "first_frame"}) || string(sub3.files["frame_a"]) != string(pngBytes) {
		t.Fatalf("unexpected low-level multipart submit: %+v", sub3)
	}

	// 6. Wait, history, task, task-file.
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

	// 7. Retry JSON turn (result + url) succeeds as JSON; extra --reference rejected.
	run(false, "retry", "failed-json", "--reference", file, "--allow-write")
	run(true, "retry", "failed-json", "--allow-write")
	if len(received) != 4 {
		t.Fatalf("got %d submissions, want 4", len(received))
	}
	sub4 := received[3]
	if sub4.isMultipart || sub4.req.Key != "own-key" || len(sub4.req.Inputs) != 2 ||
		sub4.req.Inputs[0] != (createInput{Kind: "result", Role: "reference", TaskID: "task-0", FileID: "file-0"}) ||
		sub4.req.Inputs[1] != (createInput{Kind: "url", Role: "reference", URL: "https://cdn.example.com/clip", MediaKind: "video"}) {
		t.Fatalf("unexpected json retry: %+v", sub4)
	}

	// 8. Retry upload turn without --reference gives clear error; with --reference sends direct multipart preserving role & order.
	errOut := run(false, "retry", "failed-upload", "--allow-write")
	if !strings.Contains(errOut, "does not store") || !strings.Contains(errOut, "--reference") {
		t.Fatalf("expected clear re-attach error, got: %s", errOut)
	}
	run(true, "retry", "failed-upload", "--reference", file, "--allow-write")
	if len(received) != 5 {
		t.Fatalf("got %d submissions, want 5", len(received))
	}
	sub5 := received[4]
	if !sub5.isMultipart || sub5.req.Key != "default" || len(sub5.req.Inputs) != 2 ||
		sub5.req.Inputs[0] != (createInput{Kind: "upload", Role: "first_frame", FileField: "file_0"}) ||
		sub5.req.Inputs[1] != (createInput{Kind: "result", Role: "last_frame", TaskID: "task-9", FileID: "file-9"}) ||
		string(sub5.files["file_0"]) != string(pngBytes) {
		t.Fatalf("unexpected multipart retry: %+v", sub5)
	}

	// 9. Non-retryable turn fails.
	run(false, "retry", "blocked", "--allow-write")
	if polls != 2 {
		t.Fatalf("%d polls, want 2", polls)
	}

	// 10. Short-lived token issuance uses /api/account/whoami via Runner.Identity.
	secret := filepath.Join(dir, "key.json")
	tokenOut := run(true, "token", "--model", "paint", "--allow-write", "--confirm", "createLLMToken", "--secret-out", secret)
	b, err := os.ReadFile(secret)
	if err != nil || !bytes.Contains(b, []byte("test-secret-value")) || strings.Contains(tokenOut, "test-secret-value") {
		t.Fatalf("secret export failed: %v", err)
	}
}

func TestWhoamiCommandFallsBackToLegacyAdminEndpoint(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CCHP_CONFIG_DIR", filepath.Join(dir, "config"))
	t.Setenv("CCHP_CACHE_DIR", filepath.Join(dir, "cache"))
	t.Setenv("CCHP_TOKEN_FILE", "")
	t.Setenv("CCHP_TOKEN", "cch_auth_live_TESTPREFIX_secretpart123")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/whoami":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"title":"Not Found","status":404}`)
		case "/api/admin/whoami":
			fmt.Fprint(w, `{"organization_id":"org-old","org_role":"owner"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("CCHP_BASE_URL", srv.URL)

	var out, stderr bytes.Buffer
	code := Run([]string{"whoami", "--json"}, IO{Out: &out, Err: &stderr, In: strings.NewReader("")}, BuildInfo{})
	if code != 0 {
		t.Fatalf("whoami exit %d stdout=%s stderr=%s", code, out.String(), stderr.String())
	}
	if !strings.Contains(out.String(), `"operation":"getWhoami"`) || !strings.Contains(out.String(), `"organization_id":"org-old"`) {
		t.Fatalf("unexpected whoami output: %s", out.String())
	}
}
