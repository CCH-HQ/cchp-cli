package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/CCH-HQ/cchp-cli/internal/auth"
	"github.com/CCH-HQ/cchp-cli/internal/contract"
)

func testRunnerForWhoami(t *testing.T) *Runner {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CCHP_CREDENTIAL_STORE", "file")
	t.Setenv("CCHP_BASE_URL", "")
	t.Setenv("CCHP_TOKEN", "")
	t.Setenv("CCHP_TOKEN_FILE", "")
	store, err := auth.OpenStore(auth.Dirs{Config: filepath.Join(dir, "config"), Cache: filepath.Join(dir, "cache")})
	if err != nil {
		t.Fatal(err)
	}
	return New(store, "test")
}

func TestWhoamiUsesAccountEndpoint(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/whoami":
			fmt.Fprint(w, `{"organization_id":"org-1","org_role":"member","token_kind":"management-api"}`)
		case "/api/account/me":
			fmt.Fprint(w, `{"user":{"email":"member@example.com","displayName":"Member"},"organizations":[{"id":"org-1","name":"Acme"}]}`)
		case "/api/admin/whoami":
			t.Errorf("should not call /api/admin/whoami when /api/account/whoami succeeds")
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	id, err := testRunnerForWhoami(t).Whoami(context.Background(), &auth.Credential{
		Server: srv.URL,
		Token:  "cch_auth_live_TESTPREFIX_secretpart123",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id.OrganizationID != "org-1" || id.OrganizationName != "Acme" || id.Email != "member@example.com" || id.OrgRole != "member" {
		t.Fatalf("unexpected identity %+v", id)
	}
	if len(paths) != 2 || paths[0] != "/api/account/whoami" || paths[1] != "/api/account/me" {
		t.Fatalf("unexpected paths %v", paths)
	}
}

func TestWhoamiFallsBackToAdminOn404(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/whoami":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"title":"Not Found","status":404}`)
		case "/api/admin/whoami":
			fmt.Fprint(w, `{"organization_id":"org-legacy","org_role":"owner"}`)
		case "/api/account/me":
			fmt.Fprint(w, `{"user":{"email":"legacy@example.com","displayName":"Legacy"},"organizations":[{"id":"org-legacy","name":"Legacy Org"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	id, err := testRunnerForWhoami(t).Whoami(context.Background(), &auth.Credential{
		Server: srv.URL,
		Token:  "cch_auth_live_TESTPREFIX_secretpart123",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id.OrganizationID != "org-legacy" || id.OrganizationName != "Legacy Org" || id.Email != "legacy@example.com" {
		t.Fatalf("unexpected identity %+v", id)
	}
	if len(paths) != 3 || paths[0] != "/api/account/whoami" || paths[1] != "/api/admin/whoami" || paths[2] != "/api/account/me" {
		t.Fatalf("unexpected paths %v", paths)
	}
}

func TestWhoamiDoesNotFallbackOn401(t *testing.T) {
	adminCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/account/whoami":
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"title":"Unauthorized","status":401}`)
		case "/api/admin/whoami":
			adminCalled = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	_, err := testRunnerForWhoami(t).Whoami(context.Background(), &auth.Credential{
		Server: srv.URL,
		Token:  "cch_auth_live_TESTPREFIX_bad",
	})
	var f *contract.Failure
	if !errors.As(err, &f) || f.Status != http.StatusUnauthorized {
		t.Fatalf("want 401 failure, got %v", err)
	}
	if adminCalled {
		t.Fatal("must not fall back to /api/admin/whoami on 401")
	}
}
