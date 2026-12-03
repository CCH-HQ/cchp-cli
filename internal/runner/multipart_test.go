package runner

import (
	"context"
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

	"github.com/CCH-HQ/cchp-cli/internal/auth"
	"github.com/CCH-HQ/cchp-cli/internal/contract"
)

func TestSubmitCreateTurnMultipartAndDryRun(t *testing.T) {
	dir := t.TempDir()
	pngPath := filepath.Join(dir, "ref.png")
	pngBytes := []byte("\x89PNG\r\n\x1a\n1234567890")
	if err := os.WriteFile(pngPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	var calls int
	var gotPayload string
	var gotFile []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/account/create/turns" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "multipart/form-data" {
			t.Errorf("content-type %q (%v)", r.Header.Get("Content-Type"), err)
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
				break
			}
			b, _ := io.ReadAll(p)
			if p.FormName() == "payload" {
				gotPayload = string(b)
			} else if p.FormName() == "file_0" {
				gotFile = b
			}
			_ = p.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"turn":{"id":"turn-1"}}`)
	}))
	defer srv.Close()

	t.Setenv("CCHP_CREDENTIAL_STORE", "file")
	t.Setenv("CCHP_BASE_URL", srv.URL)
	t.Setenv("CCHP_TOKEN", "cch_auth_live_TESTPREFIX_secretpart123")
	t.Setenv("CCHP_TOKEN_FILE", "")

	store, err := auth.OpenStore(auth.Dirs{Config: filepath.Join(dir, "config"), Cache: filepath.Join(dir, "cache")})
	if err != nil {
		t.Fatal(err)
	}
	r := New(store, "test")
	op := mustOp(t, "submitCreateTurn")
	if op.Body == nil || op.Body.MultipartPayloadField != "payload" {
		t.Fatalf("submitCreateTurn body metadata %+v", op.Body)
	}

	payload := []byte(`{"model":"paint","key":"default","prompt":"hello","inputs":[{"kind":"upload","fileField":"file_0"}]}`)

	// Reserved "payload" field name in FormFiles must be rejected locally.
	_, err = r.Run(context.Background(), Options{
		Op:         op,
		Body:       payload,
		FormFiles:  map[string]string{"payload": pngPath},
		Agent:      true,
		AllowWrite: true,
	})
	var f *contract.Failure
	if !errors.As(err, &f) || f.Err.Kind != contract.KindUsage || !strings.Contains(f.Err.Message, "reserved") {
		t.Fatalf("want reserved-field usage error, got %v", err)
	}

	// Schema validation still runs on payload JSON before sending multipart.
	_, err = r.Run(context.Background(), Options{
		Op:         op,
		Body:       []byte(`{"model":"paint","key":"default","prompt":"hello","inputs":[{"kind":"attachment","attachmentId":"old"}]}`),
		FormFiles:  map[string]string{"file_0": pngPath},
		Agent:      true,
		AllowWrite: true,
	})
	f = nil
	if !errors.As(err, &f) || f.Err.Kind != contract.KindInvalidInput {
		t.Fatalf("want invalid_input schema error for removed attachment kind, got %v", err)
	}

	// Dry run previews payload JSON + file names & sizes without calling the server.
	dryRes, err := r.Run(context.Background(), Options{
		Op:        op,
		Body:      payload,
		FormFiles: map[string]string{"file_0": pngPath},
		Agent:     true,
		DryRun:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("dry run hit server %d times", calls)
	}
	if dryRes.DryRun == nil || !strings.Contains(string(dryRes.DryRun.Body), `"fileField":"file_0"`) {
		t.Fatalf("unexpected dry run body: %+v", dryRes.DryRun)
	}
	if !strings.Contains(dryRes.DryRun.BodyText, "payload=JSON") || !strings.Contains(dryRes.DryRun.BodyText, fmt.Sprintf("file_0=ref.png (%d bytes)", len(pngBytes))) {
		t.Fatalf("unexpected dry run body_text: %q", dryRes.DryRun.BodyText)
	}

	// Live run sends ONE direct multipart request.
	liveRes, err := r.Run(context.Background(), Options{
		Op:         op,
		Body:       payload,
		FormFiles:  map[string]string{"file_0": pngPath},
		Agent:      true,
		AllowWrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || !liveRes.OK || liveRes.Status != http.StatusAccepted {
		t.Fatalf("calls=%d res=%+v", calls, liveRes)
	}
	if gotPayload != string(payload) || string(gotFile) != string(pngBytes) {
		t.Fatalf("server got payload=%q file=%q", gotPayload, gotFile)
	}
}
