//go:build e2e

// End-to-end tests against a real CCHP server started by scripts/e2e/up.sh and
// prepared by scripts/e2e/bootstrap.sh. They run the built cchp binary.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CCH-HQ/cchp-cli/internal/assets"
)

var (
	binary     string
	baseURL    string
	adminToken string
	limitedTok string
)

func TestMain(m *testing.M) {
	baseURL = mustEnv("CCHP_E2E_BASE_URL")
	adminToken = readSecret(mustEnv("CCHP_E2E_ADMIN_TOKEN_FILE"))
	limitedTok = readSecret(mustEnv("CCHP_E2E_LIMITED_TOKEN_FILE"))
	dir, err := os.MkdirTemp("", "cchp-e2e-bin-")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "cchp")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/cchp")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		panic(name + " is not set; run scripts/e2e/up.sh and scripts/e2e/bootstrap.sh")
	}
	return v
}

func readSecret(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return strings.TrimSpace(string(data))
}

type result struct {
	OK         bool            `json:"ok"`
	Operation  string          `json:"operation"`
	Status     int             `json:"status"`
	RequestID  string          `json:"request_id"`
	Data       json.RawMessage `json:"data"`
	Outcome    string          `json:"outcome"`
	Pagination *struct {
		Pages      int    `json:"pages"`
		Items      int    `json:"items"`
		HasMore    bool   `json:"has_more"`
		NextCursor string `json:"next_cursor"`
	} `json:"pagination"`
	Secret *struct {
		Path   string   `json:"path"`
		Fields []string `json:"fields"`
	} `json:"secret"`
	File *struct {
		Path  string `json:"path"`
		Bytes int64  `json:"bytes"`
	} `json:"file"`
	DryRun *struct {
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"dry_run"`
	Error *struct {
		Kind               string `json:"kind"`
		Message            string `json:"message"`
		RequiredPermission string `json:"required_permission"`
		ChallengeAction    string `json:"challenge_action"`
		Fields             []struct {
			Location string `json:"location"`
			Message  string `json:"message"`
		} `json:"fields"`
	} `json:"error"`
}

type run struct {
	exit   int
	stdout string
	stderr string
	res    result
}

// cchp runs the binary in agent mode with an isolated config directory.
func cchp(t *testing.T, env []string, stdin string, args ...string) run {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := run{stdout: stdout.String(), stderr: stderr.String()}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		r.exit = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("running cchp %v: %v", args, err)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if last := lines[len(lines)-1]; strings.HasPrefix(last, "{") {
		if err := json.Unmarshal([]byte(last), &r.res); err != nil {
			t.Fatalf("cchp %v printed invalid JSON: %v\n%s", args, err, r.stdout)
		}
	}
	return r
}

// session is an isolated cchp home signed in with the admin token.
type session struct {
	env []string
}

func newSession(t *testing.T) *session {
	t.Helper()
	dir := t.TempDir()
	env := []string{
		"CCHP_CONFIG_DIR=" + filepath.Join(dir, "config"),
		"CCHP_CACHE_DIR=" + filepath.Join(dir, "cache"),
		"CCHP_CREDENTIAL_STORE=file",
		"CCHP_TOKEN=", "CCHP_TOKEN_FILE=", "CCHP_BASE_URL=",
	}
	s := &session{env: env}
	r := cchp(t, env, adminToken, "login", "--server", baseURL, "--token-stdin", "--json")
	if r.exit != 0 || !r.res.OK {
		t.Fatalf("login failed: %d %s %s", r.exit, r.stdout, r.stderr)
	}
	return s
}

func (s *session) run(t *testing.T, stdin string, args ...string) run {
	t.Helper()
	return cchp(t, s.env, stdin, append(args, "--json")...)
}

func expectOK(t *testing.T, r run) {
	t.Helper()
	if r.exit != 0 || !r.res.OK {
		t.Fatalf("want success, got exit %d\nstdout: %s\nstderr: %s", r.exit, r.stdout, r.stderr)
	}
}

func expectFail(t *testing.T, r run, exit int, kind string) {
	t.Helper()
	if r.exit != exit || r.res.OK || r.res.Error == nil || r.res.Error.Kind != kind {
		t.Fatalf("want exit %d kind %s, got exit %d\nstdout: %s\nstderr: %s", exit, kind, r.exit, r.stdout, r.stderr)
	}
	if strings.TrimSpace(r.stderr) == "" {
		t.Fatal("failures must explain themselves on stderr")
	}
}

func TestLoginStatusWhoami(t *testing.T) {
	s := newSession(t)
	if strings.Contains(s.run(t, "", "status").stdout, adminToken) {
		t.Fatal("status printed the token")
	}
	r := s.run(t, "", "status")
	expectOK(t, r)
	var st struct {
		Server     string `json:"server"`
		TokenWorks bool   `json:"token_works"`
		Identity   struct {
			OrganizationID string `json:"organization_id"`
			TokenKind      string `json:"token_kind"`
		} `json:"identity"`
	}
	if err := json.Unmarshal(r.res.Data, &st); err != nil {
		t.Fatal(err)
	}
	if !st.TokenWorks || st.Identity.TokenKind != "management-api" || st.Identity.OrganizationID == "" {
		t.Fatalf("status %+v", st)
	}
	r = s.run(t, "", "whoami")
	expectOK(t, r)
	if (r.res.Operation != "getAccountWhoami" && r.res.Operation != "getWhoami") || r.res.Status != 200 || r.res.RequestID == "" {
		t.Fatalf("whoami %+v", r.res)
	}
	// A wrong token is rejected and nothing is saved.
	bad := cchp(t, s.env, "cch_auth_live_NOPE_nope", "login", "--server", baseURL, "--token-stdin", "--json")
	expectFail(t, bad, 3, "unauthorized")
	expectOK(t, s.run(t, "", "status"))
	r = s.run(t, "", "logout")
	expectOK(t, r)
	expectFail(t, s.run(t, "", "status"), 14, "not_signed_in")
}

func TestEnvironmentCredentials(t *testing.T) {
	dir := t.TempDir()
	env := []string{"CCHP_CONFIG_DIR=" + dir, "CCHP_CACHE_DIR=" + filepath.Join(dir, "cache"), "CCHP_BASE_URL=" + baseURL, "CCHP_TOKEN=" + adminToken, "CCHP_TOKEN_FILE="}
	expectOK(t, cchp(t, env, "", "whoami", "--json"))
}

func TestDiscoveryWorksOffline(t *testing.T) {
	dir := t.TempDir()
	env := []string{"CCHP_CONFIG_DIR=" + dir, "CCHP_CACHE_DIR=" + dir, "CCHP_BASE_URL=", "CCHP_TOKEN=", "CCHP_TOKEN_FILE="}
	r := cchp(t, env, "", "commands", "--search", "provider keys", "--json")
	expectOK(t, r)
	var list struct {
		Count    int `json:"count"`
		Commands []struct {
			Operation string `json:"operation"`
			Command   string `json:"command"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(r.res.Data, &list); err != nil {
		t.Fatal(err)
	}
	if list.Count == 0 || list.Commands[0].Operation != "listProviderKeyPage" || list.Commands[0].Command != "cchp keys list" {
		t.Fatalf("search %+v", list)
	}
	r = cchp(t, env, "", "schema", "createAPIKey", "--json")
	expectOK(t, r)
	if !strings.Contains(string(r.res.Data), `"body_schema"`) || !strings.Contains(string(r.res.Data), `"permissions"`) {
		t.Fatalf("schema %s", r.res.Data)
	}
	r = cchp(t, env, "", "commands", "show", "deleteOrgProvider", "--json")
	expectOK(t, r)
	if !strings.Contains(string(r.res.Data), "--confirm deleteOrgProvider") {
		t.Fatalf("show %s", r.res.Data)
	}
	r = cchp(t, env, "", "version", "--json")
	expectOK(t, r)
	if !strings.Contains(string(r.res.Data), `"commit":"`+assets.Catalog().Source.Commit+`"`) {
		t.Fatalf("version %s", r.res.Data)
	}
	expectFail(t, cchp(t, env, "", "api", "noSuchOperation", "--json"), 2, "usage")
}

func TestAPICallsAndHumanAliasesShareOnePath(t *testing.T) {
	s := newSession(t)
	a := s.run(t, "", "api", "listOrgProviders", "--limit", "1")
	b := s.run(t, "", "providers", "list", "--limit", "1")
	expectOK(t, a)
	expectOK(t, b)
	if a.res.Operation != "listOrgProviders" || b.res.Operation != "listOrgProviders" {
		t.Fatalf("operations %s %s", a.res.Operation, b.res.Operation)
	}
}

func createProvider(t *testing.T, s *session, name string) string {
	t.Helper()
	r := s.run(t, `{"name":"`+name+`"}`, "api", "createOrgProvider", "--body-file", "-", "--allow-write")
	expectOK(t, r)
	if r.res.Outcome != "applied" {
		t.Fatalf("outcome %q", r.res.Outcome)
	}
	var out struct {
		Provider struct {
			ID string `json:"id"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(r.res.Data, &out); err != nil {
		t.Fatal(err)
	}
	return out.Provider.ID
}

func TestMutationNeedsAllowWriteAndBodiesArriveExactly(t *testing.T) {
	s := newSession(t)
	body := `{"name":"Exact ` + fmt.Sprint(time.Now().UnixNano()) + `","notes":"","enabled":false,"cost_multiplier_ppm":0}`
	expectFail(t, s.run(t, body, "api", "createOrgProvider", "--body-file", "-"), 13, "policy")
	r := s.run(t, body, "api", "createOrgProvider", "--body-file", "-", "--allow-write")
	expectOK(t, r)
	var out struct {
		Provider struct {
			ID                string `json:"id"`
			Enabled           *bool  `json:"enabled"`
			CostMultiplierPPM *int64 `json:"cost_multiplier_ppm"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(r.res.Data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Provider.Enabled == nil || *out.Provider.Enabled || out.Provider.CostMultiplierPPM == nil || *out.Provider.CostMultiplierPPM != 0 {
		t.Fatalf("false and 0 did not arrive: %s", r.res.Data)
	}
	// Deleting needs --confirm naming the operation.
	expectFail(t, s.run(t, "", "api", "deleteOrgProvider", "--provider-id", out.Provider.ID, "--allow-write"), 13, "policy")
	expectFail(t, s.run(t, "", "api", "deleteOrgProvider", "--provider-id", out.Provider.ID, "--allow-write", "--confirm", "deleteModel"), 13, "policy")
	expectOK(t, s.run(t, "", "api", "deleteOrgProvider", "--provider-id", out.Provider.ID, "--allow-write", "--confirm", "deleteOrgProvider"))
}

func TestPagination(t *testing.T) {
	s := newSession(t)
	for i := 0; i < 4; i++ {
		createProvider(t, s, fmt.Sprintf("Page %d %d", i, time.Now().UnixNano()))
	}
	r := s.run(t, "", "api", "listOrgProviders", "--limit", "2")
	expectOK(t, r)
	p := r.res.Pagination
	if p == nil || p.Pages != 1 || p.Items != 2 || !p.HasMore || p.NextCursor == "" {
		t.Fatalf("first page %+v", p)
	}
	next := s.run(t, "", "api", "listOrgProviders", "--limit", "2", "--cursor", p.NextCursor)
	expectOK(t, next)
	if next.res.Pagination.Items == 0 || string(next.res.Data) == string(r.res.Data) {
		t.Fatalf("second page %+v", next.res.Pagination)
	}
	all := s.run(t, "", "api", "listOrgProviders", "--limit", "2", "--page-limit", "50")
	expectOK(t, all)
	if all.res.Pagination.HasMore || all.res.Pagination.Pages < 2 || all.res.Pagination.Items < 3 {
		t.Fatalf("all pages %+v", all.res.Pagination)
	}
	some := s.run(t, "", "api", "listOrgProviders", "--limit", "2", "--page-limit", "50", "--max-items", "3")
	expectOK(t, some)
	if some.res.Pagination.Items != 3 || !some.res.Pagination.HasMore {
		t.Fatalf("max items %+v", some.res.Pagination)
	}
}

func createProviderKey(t *testing.T, s *session, providerID, name string) string {
	t.Helper()
	body := `{"name":"` + name + `","api_key":"sk-e2e-` + fmt.Sprint(time.Now().UnixNano()) + `","model_whitelist":[{"match_type":"regex","pattern":"gpt-.*"}]}`
	r := s.run(t, body, "keys", "create", providerID, "--body-file", "-", "--allow-write")
	expectOK(t, r)
	var out struct {
		Key struct {
			ID string `json:"id"`
		} `json:"key"`
	}
	if err := json.Unmarshal(r.res.Data, &out); err != nil {
		t.Fatal(err)
	}
	return out.Key.ID
}

func TestProviderKeysListPagesByProvider(t *testing.T) {
	s := newSession(t)
	provider := createProvider(t, s, fmt.Sprintf("Keys %d", time.Now().UnixNano()))
	want := map[string]bool{}
	for i := 0; i < 3; i++ {
		want[createProviderKey(t, s, provider, fmt.Sprintf("key-%d", i))] = true
	}
	type page struct {
		Keys []struct {
			ID         string `json:"id"`
			ProviderID string `json:"provider_id"`
		} `json:"keys"`
	}
	first := s.run(t, "", "keys", "list", "--provider-id", provider, "--limit", "2")
	expectOK(t, first)
	if first.res.Operation != "listProviderKeyPage" {
		t.Fatalf("operation %s", first.res.Operation)
	}
	p := first.res.Pagination
	if p == nil || p.Items != 2 || !p.HasMore || p.NextCursor == "" {
		t.Fatalf("first page %+v", p)
	}
	rest := s.run(t, "", "keys", "list", "--provider-id", provider, "--limit", "2", "--after", p.NextCursor)
	expectOK(t, rest)
	if rest.res.Pagination.Items != 1 || rest.res.Pagination.HasMore {
		t.Fatalf("second page %+v", rest.res.Pagination)
	}
	all := s.run(t, "", "keys", "list", "--provider-id", provider, "--limit", "2", "--page-limit", "10")
	expectOK(t, all)
	if all.res.Pagination.Pages != 2 || all.res.Pagination.Items != 3 || all.res.Pagination.HasMore {
		t.Fatalf("all pages %+v", all.res.Pagination)
	}
	var got page
	if err := json.Unmarshal(all.res.Data, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range got.Keys {
		if k.ProviderID != provider || !want[k.ID] {
			t.Fatalf("key %+v is not one of the provider's keys", k)
		}
		delete(want, k.ID)
	}
	if len(want) != 0 {
		t.Fatalf("keys missing from the list: %v", want)
	}
}

type proxySet struct {
	Mode    string `json:"mode"`
	Proxies []struct {
		Name        string `json:"name"`
		Host        string `json:"host"`
		Username    string `json:"username"`
		HasPassword bool   `json:"hasPassword"`
	} `json:"proxies"`
}

func readProxySet(t *testing.T, r run) proxySet {
	t.Helper()
	expectOK(t, r)
	var set proxySet
	if err := json.Unmarshal(r.res.Data, &set); err != nil {
		t.Fatal(err)
	}
	return set
}

// CCHP v1.0.13 gives providers and keys their own outbound proxy lists.
// Saving replaces the whole list, so it needs --confirm; passwords go to the
// server, never back out, and a dry run masks them.
func TestNetworkProxiesReplaceTheListAndNeverShowPasswords(t *testing.T) {
	s := newSession(t)
	provider := createProvider(t, s, fmt.Sprintf("Proxies %d", time.Now().UnixNano()))
	key := createProviderKey(t, s, provider, "proxied")
	// Leave no password proxy behind: while one exists, the CCHP v1.0.17 control
	// plane cannot build its routing graph and cchp providers group-routing fails.
	t.Cleanup(func() {
		expectOK(t, s.run(t, `{"mode":"failover","proxies":[]}`, "providers", "set-network-proxies", provider, "--body-file", "-", "--allow-write", "--confirm", "saveProviderNetworkProxies"))
	})
	const password = "pw-e2e-never-shown"
	body := `{"mode":"failover","proxies":[{"name":"office","scheme":"http","host":"127.0.0.1","port":3128,"username":"u","password":"` + password + `"}]}`

	if set := readProxySet(t, s.run(t, "", "providers", "network-proxies", provider)); len(set.Proxies) != 0 {
		t.Fatalf("a new provider follows the global proxy: %+v", set)
	}
	expectFail(t, s.run(t, body, "providers", "set-network-proxies", provider, "--body-file", "-", "--allow-write"), 13, "policy")
	dry := s.run(t, body, "providers", "set-network-proxies", provider, "--body-file", "-", "--dry-run")
	expectOK(t, dry)
	if strings.Contains(dry.stdout, password) || !strings.Contains(string(dry.res.DryRun.Body), `"password":"[redacted]"`) {
		t.Fatalf("dry run body %s", dry.res.DryRun.Body)
	}
	saved := s.run(t, body, "providers", "set-network-proxies", provider, "--body-file", "-", "--allow-write", "--confirm", "saveProviderNetworkProxies")
	set := readProxySet(t, saved)
	if saved.res.Outcome != "applied" || len(set.Proxies) != 1 || !set.Proxies[0].HasPassword || set.Proxies[0].Username != "u" || strings.Contains(saved.stdout, password) {
		t.Fatalf("saved %s", saved.stdout)
	}
	shown := s.run(t, "", "providers", "network-proxies", provider)
	if set := readProxySet(t, shown); len(set.Proxies) != 1 || set.Proxies[0].Name != "office" || strings.Contains(shown.stdout, password) {
		t.Fatalf("provider proxies %s", shown.stdout)
	}

	if set := readProxySet(t, s.run(t, "", "keys", "network-proxies", provider, key)); len(set.Proxies) != 0 {
		t.Fatalf("a new key follows its provider: %+v", set)
	}
	keySaved := s.run(t, body, "keys", "set-network-proxies", provider, key, "--body-file", "-", "--allow-write", "--confirm", "saveProviderKeyNetworkProxies")
	if set := readProxySet(t, keySaved); len(set.Proxies) != 1 || !set.Proxies[0].HasPassword {
		t.Fatalf("key proxies %s", keySaved.stdout)
	}
	cleared := s.run(t, `{"mode":"failover","proxies":[]}`, "keys", "set-network-proxies", provider, key, "--body-file", "-", "--allow-write", "--confirm", "saveProviderKeyNetworkProxies")
	if set := readProxySet(t, cleared); len(set.Proxies) != 0 {
		t.Fatalf("an empty list makes the key follow its provider again: %s", cleared.stdout)
	}
	if set := readProxySet(t, s.run(t, "", "admin", "network-proxy")); set.Mode == "" {
		t.Fatalf("global proxy %+v", set)
	}
}

func TestStorageTestDryRunMasksTheSecretKey(t *testing.T) {
	s := newSession(t)
	body := `{"backend":"s3","s3_bucket":"b","s3_region":"us-east-1","s3_endpoint":"https://s3.example.com","s3_access_key_id":"AKIAE2E","s3_secret_access_key":"sak-e2e-never-shown"}`
	r := s.run(t, body, "org", "test-storage", "--body-file", "-", "--dry-run")
	expectOK(t, r)
	if strings.Contains(r.stdout, "sak-e2e-never-shown") || !strings.Contains(string(r.res.DryRun.Body), `"s3_secret_access_key":"[redacted]"`) ||
		!strings.Contains(string(r.res.DryRun.Body), `"s3_access_key_id":"AKIAE2E"`) {
		t.Fatalf("dry run body %s", r.res.DryRun.Body)
	}
}

// The other reads CCHP v1.0.13 added answer a management token.
func TestReadsAddedInV1013(t *testing.T) {
	s := newSession(t)
	r := s.run(t, "", "account", "bootstrap", "--locale", "en-US")
	expectOK(t, r)
	var boot struct {
		Me struct {
			TokenKind string `json:"tokenKind"`
		} `json:"me"`
		Permissions map[string]any `json:"permissions"`
	}
	if err := json.Unmarshal(r.res.Data, &boot); err != nil {
		t.Fatal(err)
	}
	if boot.Me.TokenKind == "" || boot.Permissions == nil {
		t.Fatalf("bootstrap %s", r.res.Data)
	}
	expectOK(t, s.run(t, "", "account", "sidebar"))

	r = s.run(t, `{"requests":[{"path":"/api/account/usage/summary","query":"range=24h"},{"path":"/api/account/usage/view-policy","query":""}]}`, "usage", "batch", "--body-file", "-")
	expectOK(t, r)
	var batch struct {
		Results []struct {
			Status int `json:"status"`
		} `json:"results"`
	}
	if err := json.Unmarshal(r.res.Data, &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Results) != 2 || batch.Results[0].Status != 200 || batch.Results[1].Status != 200 {
		t.Fatalf("usage batch answers each query: %s", r.stdout)
	}

	r = s.run(t, "", "billing", "org-billing")
	expectOK(t, r)
	if !strings.Contains(string(r.res.Data), `"cap":{`) {
		t.Fatalf("org billing shows the organization's credit limit: %s", r.res.Data)
	}
	expectOK(t, s.run(t, "", "admin", "web-vitals", "--hours", "24"))
	expectOK(t, s.run(t, "", "models", "price-table-sync"))
}

// Operations CCHP v1.0.16 added answer a management token, mask raw upstream
// api_keys in dry runs, and gate quota resets behind --confirm.
func TestOperationsAddedInV1016(t *testing.T) {
	s := newSession(t)
	provider := createProvider(t, s, fmt.Sprintf("NewAPI %d", time.Now().UnixNano()))

	r := s.run(t, "", "providers", "new-api-group-sync", provider)
	expectOK(t, r)
	if !strings.Contains(string(r.res.Data), `"provider_id":"`+provider+`"`) {
		t.Fatalf("new-api-group-sync %s", r.res.Data)
	}

	dry := s.run(t, `{"api_keys":["sk-e2e-never-shown"]}`, "keys", "lookup-upstream", provider, "--body-file", "-", "--dry-run")
	expectOK(t, dry)
	if strings.Contains(dry.stdout, "sk-e2e-never-shown") || !strings.Contains(string(dry.res.DryRun.Body), `"api_keys":"[redacted]"`) {
		t.Fatalf("lookup-upstream dry run body %s", dry.res.DryRun.Body)
	}

	teams := s.run(t, "", "org", "teams")
	expectOK(t, teams)
	var teamList struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(teams.res.Data, &teamList); err != nil {
		t.Fatal(err)
	}
	if len(teamList.Items) == 0 {
		t.Fatalf("expected at least one team: %s", teams.res.Data)
	}
	tpg := s.run(t, "", "org", "team-provider-groups", teamList.Items[0].ID)
	expectOK(t, tpg)
	if !strings.Contains(string(tpg.res.Data), `"groups":`) {
		t.Fatalf("team-provider-groups %s", tpg.res.Data)
	}

	me := s.run(t, "", "account", "me")
	expectOK(t, me)
	var account struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(me.res.Data, &account); err != nil {
		t.Fatal(err)
	}
	if account.User.ID == "" {
		t.Fatalf("account me %s", me.res.Data)
	}
	ref := s.run(t, "", "org", "member-referral", account.User.ID)
	expectOK(t, ref)
	if !strings.Contains(string(ref.res.Data), `"userId":"`+account.User.ID+`"`) {
		t.Fatalf("member-referral %s", ref.res.Data)
	}

	// Quota usage reset is destructive and requires --confirm.
	expectFail(t, s.run(t, `{"reason":"e2e policy check"}`, "billing", "reset-member-quota-usage", account.User.ID, "--body-file", "-", "--allow-write"), 13, "policy")
	resetDry := s.run(t, `{"reason":"e2e dry run"}`, "billing", "reset-member-quota-usage", account.User.ID, "--body-file", "-", "--dry-run")
	expectOK(t, resetDry)

	// New query flags added in v1.0.16 work against the live server and encode cleanly.
	expectOK(t, s.run(t, "", "requests", "list", "--include-empty-model", "--limit", "1"))
	upd := s.run(t, "", "admin", "check-updates", "--channel", "stable", "--locale", "en-US", "--dry-run")
	expectOK(t, upd)
	if upd.res.DryRun == nil || !strings.Contains(upd.res.DryRun.URL, "channel=stable") || !strings.Contains(upd.res.DryRun.URL, "locale=en-US") {
		t.Fatalf("check-updates dry run URL %+v", upd.res.DryRun)
	}

	// Local member creation is excluded because the server requires a browser session.
	expectFail(t, s.run(t, "", "api", "createOrgLocalMember"), 8, "browser_session_required")
}

// Operations CCHP v1.0.17 added answer a management token: provider tests,
// client recordings and templates, the redesigned plugin system, the provider
// report and provider group routing. Plugin approvals need the browser, and the
// legacy key health checks and plugin commands are gone.
func TestOperationsAddedInV1017(t *testing.T) {
	s := newSession(t)
	provider := createProvider(t, s, fmt.Sprintf("Report %d", time.Now().UnixNano()))
	key := createProviderKey(t, s, provider, "reported")

	for _, args := range [][]string{
		{"provider-tests", "overview"},
		{"provider-tests", "response-catalog"},
		{"provider-tests", "tasks"},
		{"provider-tests", "runs", "--limit", "5"},
		{"provider-tests", "key-states", "--provider-id", provider},
		{"provider-tests", "recordings", "--limit", "5"},
		{"provider-tests", "templates", "--source", "builtin"},
		{"admin", "image-input-limits"},
		{"keys", "list", "--sort", "multiplier", "--limit", "1"},
	} {
		expectOK(t, s.run(t, "", args...))
	}

	// The plugin system is off by default; its operations answer 404 (31400)
	// until feature.plugin_system is on.
	setPluginSystem := func(on bool) {
		body := fmt.Sprintf(`{"enabled":%v,"reason":"cchp e2e"}`, on)
		expectOK(t, s.run(t, body, "admin", "set-feature-flag", "feature.plugin_system", "--body-file", "-", "--allow-write", "--confirm", "setFeatureFlag"))
	}
	off := s.run(t, "", "plugins", "list")
	if off.exit == 5 && off.res.Error != nil && off.res.Error.Kind == "not_found" {
		setPluginSystem(true)
		t.Cleanup(func() { setPluginSystem(false) })
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
			if r := s.run(t, "", "plugins", "list"); r.exit == 0 || time.Now().After(deadline) {
				break
			}
		}
	}
	for _, args := range [][]string{
		{"plugins", "list"},
		{"plugins", "catalog"},
		{"plugins", "overview"},
		{"plugins", "resources"},
		{"plugins", "platform-list"},
		{"plugins", "publishers"},
		{"plugins", "packages"},
		{"plugins", "sources"},
		{"plugins", "runners"},
		{"plugins", "settings"},
	} {
		expectOK(t, s.run(t, "", args...))
	}

	r := s.run(t, "", "providers", "report", provider)
	expectOK(t, r)
	if !strings.Contains(string(r.res.Data), key) {
		t.Fatalf("the provider report lists the provider's key %s: %s", key, r.res.Data)
	}
	expectOK(t, s.run(t, "", "providers", "key-report", provider, key))

	group := s.run(t, fmt.Sprintf(`{"name":"Routing %d"}`, time.Now().UnixNano()), "providers", "create-group", "--body-file", "-", "--allow-write")
	expectOK(t, group)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(group.res.Data, &created); err != nil || created.ID == "" {
		t.Fatalf("create-group %s", group.res.Data)
	}
	routing := s.run(t, "", "providers", "group-routing", created.ID)
	expectOK(t, routing)
	if !strings.Contains(string(routing.res.Data), `"strategy":`) {
		t.Fatalf("group-routing %s", routing.res.Data)
	}

	// The temporary recording key is a one-time secret: no --secret-out, no call.
	expectFail(t, s.run(t, `{"clientDefinitionId":"claude-code","catalogEndpointId":"anthropic.messages","providerGroupId":"none"}`, "provider-tests", "create-recording", "--body-file", "-", "--allow-write"), 13, "policy")
	// Plugin approvals reject management tokens; cchp explains instead of calling.
	expectFail(t, s.run(t, "", "api", "approveOrgPluginInstall"), 8, "browser_session_required")
	expectFail(t, s.run(t, "", "api", "testImagePreprocess"), 2, "usage")
	// The legacy health checks and plugin commands are gone.
	expectFail(t, s.run(t, "", "api", "batchTestProviderKeyLiveness"), 2, "usage")
	expectFail(t, s.run(t, "", "keys", "check"), 2, "usage")
}

func TestPermissionDenied(t *testing.T) {
	dir := t.TempDir()
	env := []string{"CCHP_CONFIG_DIR=" + dir, "CCHP_CACHE_DIR=" + dir, "CCHP_BASE_URL=" + baseURL, "CCHP_TOKEN=" + limitedTok, "CCHP_TOKEN_FILE="}
	r := cchp(t, env, "", "api", "listUsers", "--json")
	expectFail(t, r, 4, "permission_denied")
	if r.res.Status != 403 || r.res.RequestID == "" || r.res.Error.RequiredPermission != "member:read" ||
		r.res.Error.Message != "Your token can't do this. Ask an admin for the member:read permission." {
		t.Fatalf("403 %+v %+v", r.res, r.res.Error)
	}
}

func TestInvalidInput(t *testing.T) {
	s := newSession(t)
	// Caught locally against the schema, before anything is sent.
	r := s.run(t, `{"name":5}`, "api", "createAPIKey", "--body-file", "-", "--allow-write", "--confirm", "createAPIKey", "--secret-out", filepath.Join(t.TempDir(), "s.json"))
	expectFail(t, r, 7, "invalid_input")
	locations := map[string]bool{}
	for _, f := range r.res.Error.Fields {
		locations[f.Location] = true
	}
	if !locations["body.name"] || !locations["body"] {
		t.Fatalf("fields %+v", r.res.Error.Fields)
	}
	// Rejected by the server with 422.
	r = s.run(t, `{"name":"x","permissions":["no:such"]}`, "api", "createAPIKey", "--body-file", "-", "--allow-write", "--confirm", "createAPIKey", "--secret-out", filepath.Join(t.TempDir(), "s.json"))
	expectFail(t, r, 7, "validation")
	if r.res.Status != 422 || r.res.Outcome != "not_applied" {
		t.Fatalf("422 %+v", r.res)
	}
}

func setChallengeMode(t *testing.T, s *session, mode string) {
	t.Helper()
	body := `{"values":{"security.challenge.action.auth_token_create.mode":"` + mode + `"}}`
	r := s.run(t, body, "api", "saveSystemConfig", "--body-file", "-", "--allow-write", "--confirm", "saveSystemConfig")
	expectOK(t, r)
}

func TestHumanVerificationIsReportedPlainly(t *testing.T) {
	s := newSession(t)
	target, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	if host := target.Hostname(); host != "localhost" && !net.ParseIP(host).IsLoopback() {
		t.Fatal("human verification fixture requires a loopback server")
	}
	// The refusal happens before a token is submitted to the verifier. These
	// fixture values activate policy for this host without any provider calls.
	body, err := json.Marshal(map[string]any{
		"host": target.Host,
		"humanVerification": map[string]string{
			"provider": "turnstile", "siteKey": "e2e-placeholder-site", "secret": "e2e-placeholder-secret",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	binding := s.run(t, string(body), "api", "createDomainBinding", "--body-file", "-", "--allow-write")
	expectOK(t, binding)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(binding.res.Data, &created); err != nil || created.ID == "" {
		t.Fatalf("decode test domain binding: %v", err)
	}
	t.Cleanup(func() {
		expectOK(t, s.run(t, "", "api", "deleteDomainBinding", "--binding-id", created.ID, "--allow-write", "--confirm", "deleteDomainBinding"))
	})
	setChallengeMode(t, s, "enforce")
	defer setChallengeMode(t, s, "off")
	secret := filepath.Join(t.TempDir(), "s.json")
	r := s.run(t, `{"name":"challenge test","permissions":["usage:read"]}`, "api", "createAPIKey", "--body-file", "-", "--allow-write", "--confirm", "createAPIKey", "--secret-out", secret)
	expectFail(t, r, 8, "human_verification_required")
	if r.res.Status != 428 || r.res.Error.ChallengeAction != "auth_token.create" ||
		r.res.Error.Message != "This server needs you to complete a human check in the browser for this action." {
		t.Fatalf("428 %+v %+v", r.res, r.res.Error)
	}
	if _, err := os.Stat(secret); !os.IsNotExist(err) {
		t.Fatal("no secret file may exist after a refused call")
	}
}

func TestSecretGoesOnlyToTheSecretFile(t *testing.T) {
	s := newSession(t)
	secret := filepath.Join(t.TempDir(), "token.json")
	r := s.run(t, `{"name":"secret test","permissions":["usage:read"]}`, "api", "createAPIKey", "--body-file", "-", "--allow-write", "--confirm", "createAPIKey", "--secret-out", secret)
	expectOK(t, r)
	if strings.Contains(r.stdout, "cch_auth_live_") || strings.Contains(r.stderr, "cch_auth_live_") {
		t.Fatal("the new token reached stdout or stderr")
	}
	if r.res.Secret == nil || r.res.Secret.Path != secret || len(r.res.Secret.Fields) != 1 {
		t.Fatalf("secret %+v", r.res.Secret)
	}
	info, err := os.Stat(secret)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file %v %v", info, err)
	}
	data, _ := os.ReadFile(secret)
	if !strings.Contains(string(data), "cch_auth_live_") {
		t.Fatalf("secret file content %s", data)
	}
	// The new token works.
	var saved struct {
		Values struct {
			Plaintext string `json:"plaintext"`
		} `json:"values"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	env := []string{"CCHP_CONFIG_DIR=" + t.TempDir(), "CCHP_BASE_URL=" + baseURL, "CCHP_TOKEN=" + saved.Values.Plaintext, "CCHP_TOKEN_FILE="}
	expectOK(t, cchp(t, env, "", "whoami", "--json"))
}

// countingProxy is a real reverse proxy that counts what passes through it.
func countingProxy(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int64
	rp := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestDryRunSendsZeroRequests(t *testing.T) {
	proxy, count := countingProxy(t)
	dir := t.TempDir()
	env := []string{"CCHP_CONFIG_DIR=" + filepath.Join(dir, "c"), "CCHP_CACHE_DIR=" + filepath.Join(dir, "k"), "CCHP_CREDENTIAL_STORE=file", "CCHP_TOKEN=", "CCHP_TOKEN_FILE=", "CCHP_BASE_URL="}
	login := cchp(t, env, adminToken, "login", "--server", proxy.URL, "--token-stdin", "--json")
	expectOK(t, login)
	before := count.Load()
	r := cchp(t, env, `{"name":"Dry","api_key":"sk-should-not-leak"}`, "api", "createOrgProvider", "--body-file", "-", "--dry-run", "--json")
	if r.exit != 7 {
		t.Fatalf("an invalid body is refused even in a dry run: %s", r.stdout)
	}
	r = cchp(t, env, `{"name":"Dry run","notes":"keep"}`, "api", "deleteOrgProvider", "--provider-id", "p1", "--dry-run", "--json")
	expectOK(t, r)
	r = cchp(t, env, `{"name":"Dry run","notes":"keep"}`, "api", "createOrgProvider", "--body-file", "-", "--dry-run", "--json")
	expectOK(t, r)
	if got := count.Load() - before; got != 0 {
		t.Fatalf("dry runs sent %d requests", got)
	}
	if r.res.DryRun == nil || r.res.DryRun.Method != "POST" || !strings.HasPrefix(r.res.DryRun.URL, proxy.URL+"/api/account/orgs/") {
		t.Fatalf("dry run %+v", r.res.DryRun)
	}
	if strings.Contains(r.stdout, adminToken) || r.res.DryRun.Headers["Authorization"] != "Bearer [redacted]" {
		t.Fatalf("dry run exposed the token: %s", r.stdout)
	}
	if string(r.res.DryRun.Body) != `{"name":"Dry run","notes":"keep"}` {
		t.Fatalf("dry run body %s", r.res.DryRun.Body)
	}
	expectOK(t, cchp(t, env, "", "whoami", "--json"))
	if got := count.Load() - before; got != 1 {
		t.Fatalf("a real call should send exactly one request, sent %d", got)
	}
}

func TestDownloadsAndStreams(t *testing.T) {
	s := newSession(t)
	out := filepath.Join(t.TempDir(), "events.csv")
	expectFail(t, s.run(t, "", "api", "exportFinanceEvents"), 2, "usage")
	r := s.run(t, "", "api", "exportFinanceEvents", "--output", out)
	expectOK(t, r)
	if r.res.File == nil || r.res.File.Path != out {
		t.Fatalf("file %+v", r.res.File)
	}
	info, err := os.Stat(out)
	if err != nil || info.Size() != r.res.File.Bytes {
		t.Fatalf("download %v %v", info, err)
	}
	expectFail(t, s.run(t, "", "api", "exportFinanceEvents", "--output", out), 2, "usage")

	r = s.run(t, "", "api", "streamSystemHealth", "--max-events", "2", "--timeout", "30s")
	expectOK(t, r)
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], `"type":"event"`) || !strings.Contains(lines[2], `"ended":"max_events"`) {
		t.Fatalf("stream output:\n%s", r.stdout)
	}
}

func TestSkillInstall(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills", "cchp")
	r := cchp(t, nil, "", "skill", "install", "--dir", dir, "--json")
	expectOK(t, r)
	for _, f := range []string{"SKILL.md", "references/auth.md", "references/output-contract.md", "references/pagination.md", "references/errors.md", "references/workflows.md"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	expectOK(t, cchp(t, nil, "", "skill", "install", "--dir", dir, "--json"))
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	expectFail(t, cchp(t, nil, "", "skill", "install", "--dir", dir, "--json"), 2, "usage")
	expectOK(t, cchp(t, nil, "", "skill", "install", "--dir", dir, "--force", "--json"))
	r = cchp(t, nil, "", "skill", "show", "--agents-md")
	if r.exit != 0 || !strings.Contains(r.stdout, "cchp commands --search") {
		t.Fatalf("agents-md %s", r.stdout)
	}
}

func TestBrowserOnlyOperationsAreExplained(t *testing.T) {
	s := newSession(t)
	r := s.run(t, "", "api", "getMFAStatus")
	expectFail(t, r, 8, "browser_session_required")
	if r.res.Error.Message != "This server needs you to sign in from the browser for this action." {
		t.Fatalf("message %q", r.res.Error.Message)
	}
}
