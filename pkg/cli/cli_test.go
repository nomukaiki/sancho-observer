package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/nacl/box"
	"google.golang.org/protobuf/types/known/timestamppb"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1/accountv1connect"
	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1/monitorv1connect"
)

const (
	testServerID = "682cfa2f-0000-4000-8000-000000000001"
	apiKey       = "test-api-key-0123456789"
	// A well-formed ingest token: sancho_<16>_<52>.
	testSecret = "sancho_abcdefghijklmnop_" + "abcdefghijklmnopqrstuvwxyz234567abcdefghijklmnopqrst"
)

// fakeServers is the monitor API's ServerService with tokens in memory.
type fakeServers struct {
	monitorv1connect.UnimplementedServerServiceHandler
	mu      sync.Mutex
	tokens  []*monitorv1.IngestToken
	created []*monitorv1.CreateTokenRequest
	revoked []*monitorv1.RevokeTokenRequest
	n       int
}

func (f *fakeServers) ListServers(context.Context, *connect.Request[monitorv1.ListServersRequest]) (*connect.Response[monitorv1.ListServersResponse], error) {
	return connect.NewResponse(&monitorv1.ListServersResponse{Servers: []*monitorv1.McpServer{{Id: testServerID, Name: "Choo Choo"}}}), nil
}

func (f *fakeServers) CreateToken(_ context.Context, r *connect.Request[monitorv1.CreateTokenRequest]) (*connect.Response[monitorv1.CreateTokenResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Msg.GetServerId() != testServerID {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	f.n++
	f.created = append(f.created, r.Msg)
	t := &monitorv1.IngestToken{Id: "tok-" + string(rune('0'+f.n)), ServerId: testServerID, Name: r.Msg.GetName(),
		DisplayPrefix: "sancho_abcdefghijklmnop", CreateTime: timestamppb.Now(), ExpireTime: r.Msg.GetExpireTime()}
	f.tokens = append(f.tokens, t)
	return connect.NewResponse(&monitorv1.CreateTokenResponse{Token: t, TokenSecret: testSecret}), nil
}

func (f *fakeServers) ListTokens(context.Context, *connect.Request[monitorv1.ListTokensRequest]) (*connect.Response[monitorv1.ListTokensResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&monitorv1.ListTokensResponse{Tokens: f.tokens}), nil
}

func (f *fakeServers) RevokeToken(_ context.Context, r *connect.Request[monitorv1.RevokeTokenRequest]) (*connect.Response[monitorv1.RevokeTokenResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, r.Msg)
	for _, t := range f.tokens {
		if t.GetId() == r.Msg.GetId() {
			t.RevokeTime = r.Msg.GetRevokeTime()
			if t.RevokeTime == nil {
				t.RevokeTime = timestamppb.Now()
			}
		}
	}
	return connect.NewResponse(&monitorv1.RevokeTokenResponse{}), nil
}

type fakeAccount struct {
	accountv1connect.UnimplementedAccountServiceHandler
}

func (fakeAccount) GetCurrentUser(context.Context, *connect.Request[accountv1.GetCurrentUserRequest]) (*connect.Response[accountv1.GetCurrentUserResponse], error) {
	return connect.NewResponse(&accountv1.GetCurrentUserResponse{
		User: &accountv1.User{Email: "joao@example.com"}, Organization: &accountv1.Organization{Id: "org-1", Name: "Choo Choo"},
		Role: accountv1.Role_ROLE_OWNER, SignInProvider: "google",
	}), nil
}

// fakeAPI serves the monitor API at /api, accepting only the test API key.
func fakeAPI(t *testing.T) (*httptest.Server, *fakeServers) {
	t.Helper()
	fs := &fakeServers{}
	mux := http.NewServeMux()
	mux.Handle(monitorv1connect.NewServerServiceHandler(fs))
	mux.Handle(accountv1connect.NewAccountServiceHandler(fakeAccount{}))
	srv := httptest.NewServer(http.StripPrefix("/api", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"bad credentials"}`))
			return
		}
		mux.ServeHTTP(w, r)
	})))
	t.Cleanup(srv.Close)
	return srv, fs
}

// memKeyring is a fake OS keychain; fail makes it behave like a machine without one.
type memKeyring struct {
	mu    sync.Mutex
	items map[string]string
	fail  bool
}

func (k *memKeyring) Get(s, u string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail {
		return "", errors.New("no secret service")
	}
	v, ok := k.items[s+"/"+u]
	if !ok {
		return "", ErrNotFound
	}
	return v, nil
}

func (k *memKeyring) Set(s, u, v string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail {
		return errors.New("no secret service")
	}
	if k.items == nil {
		k.items = map[string]string{}
	}
	k.items[s+"/"+u] = v
	return nil
}

func (k *memKeyring) Delete(s, u string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.items[s+"/"+u]; !ok {
		return ErrNotFound
	}
	delete(k.items, s+"/"+u)
	return nil
}

type testEnv struct {
	*Env
	stdout, stderr *bytes.Buffer
	vars           map[string]string
}

func newEnv(t *testing.T, url string) *testEnv {
	t.Helper()
	te := &testEnv{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, vars: map[string]string{"SANCHO_URL": url, "SANCHO_API_KEY": apiKey}}
	te.Env = &Env{
		Stdin: strings.NewReader(""), Stdout: te.stdout, Stderr: te.stderr,
		Getenv: func(k string) string { return te.vars[k] }, ConfigDir: t.TempDir(), Keyring: &memKeyring{},
		OpenBrowser: func(string) error { return errors.New("no browser in tests") },
		HTTP:        &http.Client{Timeout: 10 * time.Second}, Now: time.Now, After: time.After,
		Run: func(context.Context, string, ...string) (string, error) { return "", errors.New("not available") },
	}
	return te
}

func (te *testEnv) run(args ...string) int {
	te.stdout.Reset()
	te.stderr.Reset()
	return Run(context.Background(), te.Env, args)
}

func TestTokensCreatePipeVersusTerminal(t *testing.T) {
	api, fs := fakeAPI(t)
	te := newEnv(t, api.URL)

	// On a terminal, without --reveal: no token is created and the person learns what to do.
	te.StdoutIsTerminal = true
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "production (Cloud Run)"); code != 2 {
		t.Fatalf("exit %d, stderr %s", code, te.stderr)
	}
	if te.stdout.Len() != 0 || !strings.Contains(te.stderr.String(), "| gcloud secrets versions add") || !strings.Contains(te.stderr.String(), "--reveal") || len(fs.created) != 0 {
		t.Fatalf("terminal: stdout %q stderr %q created %d", te.stdout, te.stderr, len(fs.created))
	}

	// Piped: exactly the token and a newline on stdout, nothing secret on stderr.
	te.StdoutIsTerminal = false
	if code := te.run("tokens", "create", "--server", "Choo Choo", "--name", "production (Cloud Run)", "--expires", "90d"); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, te.stderr)
	}
	if te.stdout.String() != testSecret+"\n" {
		t.Fatalf("stdout %q", te.stdout)
	}
	if strings.Contains(te.stderr.String(), testSecret) || !strings.Contains(te.stderr.String(), "Created ingest token sancho_abcdefghijklmnop") {
		t.Fatalf("stderr %q", te.stderr)
	}
	got := fs.created[0]
	if got.GetName() != "production (Cloud Run)" || got.GetExpireTime() == nil ||
		got.GetExpireTime().AsTime().Sub(time.Now().Add(90*24*time.Hour)).Abs() > time.Minute {
		t.Fatalf("request %v", got)
	}

	// On a terminal with --reveal.
	te.StdoutIsTerminal = true
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "laptop", "--reveal"); code != 0 || te.stdout.String() != testSecret+"\n" {
		t.Fatalf("reveal: %d %q %s", code, te.stdout, te.stderr)
	}

	// Mistakes are explained.
	for _, args := range [][]string{
		{"tokens", "create", "--server", testServerID},
		{"tokens", "create", "--server", testServerID, "--name", "x", "--to", "s3:bucket"},
		{"tokens", "create", "--server", testServerID, "--name", "x", "--expires", "soon", "--reveal"},
		{"tokens", "create", "--server", "Nope", "--name", "x", "--reveal"},
	} {
		if code := te.run(args...); code != 2 || !strings.Contains(te.stderr.String(), "Error: ") {
			t.Errorf("%v: exit %d, stderr %q", args, code, te.stderr)
		}
	}
}

func TestTokensCreateToSecretStores(t *testing.T) {
	api, fs := fakeAPI(t)
	te := newEnv(t, api.URL)
	te.StdoutIsTerminal = true // --to works on a terminal and never prints the token

	// Google Secret Manager with a fake API and fake Application Default Credentials.
	var gcpBody map[string]map[string]string
	var gcpPath, gcpAuth string
	gcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gcpPath, gcpAuth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gcpBody)
		_, _ = w.Write([]byte(`{"name":"projects/1/secrets/s/versions/2"}`))
	}))
	defer gcp.Close()
	te.GCPSecretManagerURL = gcp.URL
	te.GCPToken = func(context.Context) (string, error) { return "ya29.adc", nil }
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "production", "--to", "gcp-secret:choo-choo-514016/choo-choo-sancho-token"); code != 0 {
		t.Fatalf("gcp: %d %s", code, te.stderr)
	}
	data, _ := base64.StdEncoding.DecodeString(gcpBody["payload"]["data"])
	crc := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	if gcpPath != "/v1/projects/choo-choo-514016/secrets/choo-choo-sancho-token:addVersion" || gcpAuth != "Bearer ya29.adc" ||
		string(data) != testSecret || gcpBody["payload"]["dataCrc32c"] != itoa(crc) {
		t.Fatalf("gcp request %s %s %v", gcpPath, gcpAuth, gcpBody)
	}
	if te.stdout.Len() != 0 || strings.Contains(te.stderr.String(), testSecret) || !strings.Contains(te.stderr.String(), "stored in Secret Manager secret choo-choo-sancho-token") {
		t.Fatalf("gcp output: %q %q", te.stdout, te.stderr)
	}

	// GitHub Actions secret: sealed with the repository's public key.
	pub, priv, _ := box.GenerateKey(rand.Reader)
	var sealed struct {
		EncryptedValue string `json:"encrypted_value"`
		KeyID          string `json:"key_id"`
	}
	var ghPut string
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ghp_test" {
			w.WriteHeader(401)
			return
		}
		switch {
		case r.Method == "GET" && r.URL.Path == "/repos/acme/issues-mcp/actions/secrets/public-key":
			_ = json.NewEncoder(w).Encode(map[string]string{"key_id": "k1", "key": base64.StdEncoding.EncodeToString(pub[:])})
		case r.Method == "PUT":
			ghPut = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&sealed)
			w.WriteHeader(201)
		default:
			w.WriteHeader(404)
		}
	}))
	defer gh.Close()
	te.GitHubAPIURL = gh.URL
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "ci", "--to", "github-secret:acme/issues-mcp/SANCHO_TOKEN"); code != 1 ||
		!strings.Contains(te.stderr.String(), "GH_TOKEN") || len(fs.created) != 1 {
		t.Fatalf("github without credentials must fail before creating a token: %d %s (created %d)", code, te.stderr, len(fs.created))
	}
	te.vars["GH_TOKEN"] = "ghp_test"
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "ci", "--to", "github-secret:acme/issues-mcp/SANCHO_TOKEN"); code != 0 {
		t.Fatalf("github: %d %s", code, te.stderr)
	}
	ct, _ := base64.StdEncoding.DecodeString(sealed.EncryptedValue)
	plain, ok := box.OpenAnonymous(nil, ct, pub, priv)
	if ghPut != "/repos/acme/issues-mcp/actions/secrets/SANCHO_TOKEN" || sealed.KeyID != "k1" || !ok || string(plain) != testSecret {
		t.Fatalf("github request %s %v %q", ghPut, sealed, plain)
	}

	// A .env file: other lines kept, the token line replaced, mode 0600.
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("PORT=8080\nSANCHO_TOKEN=old\nSANCHO_ENDPOINT=https://ingest.example.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "local", "--to", "env-file:"+path); code != 0 {
		t.Fatalf("env-file: %d %s", code, te.stderr)
	}
	b, _ := os.ReadFile(path)
	st, _ := os.Stat(path)
	if string(b) != "PORT=8080\nSANCHO_TOKEN="+testSecret+"\nSANCHO_ENDPOINT=https://ingest.example.com\n" || st.Mode().Perm() != 0o600 {
		t.Fatalf("env file %q mode %v", b, st.Mode())
	}
	newPath := filepath.Join(t.TempDir(), "new.env")
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "local", "--to", "env-file:"+newPath); code != 0 {
		t.Fatalf("new env-file: %d %s", code, te.stderr)
	}
	if b, _ := os.ReadFile(newPath); string(b) != "SANCHO_TOKEN="+testSecret+"\n" {
		t.Fatalf("new env file %q", b)
	}
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

// A destination that fails after the token exists gets the token revoked, and no output,
// error or --verbose line contains it.
func TestFailedDestinationRevokesAndNeverLeaks(t *testing.T) {
	api, fs := fakeAPI(t)
	te := newEnv(t, api.URL)
	gcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		// A hostile or buggy server echoing the payload back must not leak it either.
		w.WriteHeader(404)
		_, _ = w.Write(body)
	}))
	defer gcp.Close()
	te.GCPSecretManagerURL = gcp.URL
	te.GCPToken = func(context.Context) (string, error) { return "ya29.adc", nil }
	code := te.run("tokens", "create", "--verbose", "--server", testServerID, "--name", "p", "--to", "gcp-secret:my-project/missing")
	if code != 1 || len(fs.revoked) != 1 || fs.revoked[0].GetId() != fs.tokens[0].GetId() {
		t.Fatalf("exit %d, revoked %v", code, fs.revoked)
	}
	all := te.stdout.String() + te.stderr.String()
	if strings.Contains(all, testSecret) || strings.Contains(all, "abcdefghijklmnopqrstuvwxyz234567") || strings.Contains(all, apiKey) {
		t.Fatalf("secret in output: %s", all)
	}
	if !strings.Contains(te.stderr.String(), "gcloud secrets create missing --project my-project") || !strings.Contains(te.stderr.String(), "revoked again") ||
		!strings.Contains(te.stderr.String(), "[verbose]") {
		t.Fatalf("stderr %s", te.stderr)
	}
}

func TestRedact(t *testing.T) {
	in := "token " + testSecret + " access sat_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567 refresh srt_ABCDEFGHIJ234567 header Authorization: Bearer test-api-key-0123456789"
	out := Redact(in)
	for _, secret := range []string{testSecret, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", "ABCDEFGHIJ234567", "test-api-key-0123456789"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q survived: %s", secret, out)
		}
	}
	if !strings.Contains(out, "sancho_abcdefghijklmnop_****") || !strings.Contains(out, "sat_****") {
		t.Errorf("prefixes must stay: %s", out)
	}
}

func TestTokensListRevokeRotate(t *testing.T) {
	api, fs := fakeAPI(t)
	te := newEnv(t, api.URL)
	te.StdoutIsTerminal = true
	envFile := filepath.Join(t.TempDir(), ".env")
	if code := te.run("tokens", "create", "--server", testServerID, "--name", "production", "--to", "env-file:"+envFile); code != 0 {
		t.Fatal(te.stderr)
	}
	if code := te.run("tokens", "list"); code != 0 || !strings.Contains(te.stdout.String(), "production") ||
		!strings.Contains(te.stdout.String(), "sancho_abcdefghijklmnop") || strings.Contains(te.stdout.String(), testSecret) {
		t.Fatalf("list: %d %s %s", code, te.stdout, te.stderr)
	}
	if code := te.run("tokens", "list", "--json"); code != 0 {
		t.Fatal(te.stderr)
	}
	var listed struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if err := json.Unmarshal(te.stdout.Bytes(), &listed); err != nil || len(listed.Tokens) != 1 || listed.Tokens[0]["state"] != "active" || listed.Tokens[0]["server"] != "Choo Choo" {
		t.Fatalf("list --json: %s %v", te.stdout, err)
	}

	// Rotate: a new token goes to the destination, the old one keeps working for the grace period.
	before := time.Now()
	if code := te.run("tokens", "rotate", "--server", testServerID, "--name", "production", "--to", "env-file:"+envFile, "--grace", "24h"); code != 0 {
		t.Fatalf("rotate: %s", te.stderr)
	}
	if len(fs.created) != 2 || len(fs.revoked) != 1 || fs.revoked[0].GetId() != fs.tokens[0].GetId() ||
		fs.revoked[0].GetRevokeTime().AsTime().Sub(before.Add(24*time.Hour)).Abs() > time.Minute {
		t.Fatalf("rotate: created %d revoked %v", len(fs.created), fs.revoked)
	}
	if !strings.Contains(te.stderr.String(), "keeps working until") {
		t.Fatalf("rotate output %s", te.stderr)
	}

	// Revoke by prefix (a pasted full token works too, and is not echoed).
	fs.tokens[1].DisplayPrefix = "sancho_qrstuvwxyz234567"
	if code := te.run("tokens", "revoke", "sancho_qrstuvwxyz234567_"+strings.Repeat("a", 52)); code != 0 || fs.revoked[1].GetId() != fs.tokens[1].GetId() || fs.revoked[1].GetRevokeTime() != nil {
		t.Fatalf("revoke: %d %s %v", code, te.stderr, fs.revoked)
	}
	if strings.Contains(te.stderr.String(), strings.Repeat("a", 52)) {
		t.Fatal("pasted token echoed")
	}
	if code := te.run("tokens", "revoke", "sancho_nope"); code != 2 {
		t.Fatalf("unknown prefix: %d", code)
	}
}

func TestCredentialStore(t *testing.T) {
	te := newEnv(t, "https://sancho.example.com")
	creds := &Credentials{URL: "https://sancho.example.com", AccessToken: "sat_A", RefreshToken: "srt_B", ExpiresAt: time.Now().Add(time.Hour)}

	// With a keychain: stored there, no file.
	if err := te.saveCredentials("work", creds); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(te.credentialsFile("work")); !os.IsNotExist(err) {
		t.Fatalf("file written although the keychain works: %v", err)
	}
	if got, _ := te.loadCredentials("work"); got == nil || got.RefreshToken != "srt_B" {
		t.Fatalf("load: %v", got)
	}

	// Without one: a 0600 file and a warning.
	te.Keyring.(*memKeyring).fail = true
	if err := te.saveCredentials("ci", creds); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(te.credentialsFile("ci"))
	if err != nil || st.Mode().Perm() != 0o600 || !strings.Contains(te.stderr.String(), "No system keychain") {
		t.Fatalf("fallback: %v %v %s", st, err, te.stderr)
	}
	if got, _ := te.loadCredentials("ci"); got == nil || got.AccessToken != "sat_A" {
		t.Fatalf("load fallback: %v", got)
	}
	te.deleteCredentials("ci")
	if got, _ := te.loadCredentials("ci"); got != nil {
		t.Fatal("not deleted")
	}
}

func TestWhoamiAndHelp(t *testing.T) {
	api, _ := fakeAPI(t)
	te := newEnv(t, api.URL)
	if code := te.run("whoami"); code != 0 || !strings.Contains(te.stdout.String(), "joao@example.com") || !strings.Contains(te.stdout.String(), "google") ||
		!strings.Contains(te.stdout.String(), "Choo Choo") {
		t.Fatalf("whoami: %d %s %s", code, te.stdout, te.stderr)
	}
	for _, c := range commands() {
		args := append(strings.Fields(c.name), "--help")
		if code := te.run(args...); code != 0 || !strings.Contains(te.stdout.String(), "Usage: sancho "+c.name) {
			t.Errorf("%s --help: %d %s", c.name, code, te.stdout)
		}
	}
	if code := te.run("frobnicate"); code != 2 || !strings.Contains(te.stderr.String(), "sancho --help") {
		t.Errorf("unknown command: %d %s", code, te.stderr)
	}
	// Not signed in: the error says how to sign in.
	delete(te.vars, "SANCHO_API_KEY")
	if code := te.run("servers", "list"); code != 1 || !strings.Contains(te.stderr.String(), "Run: sancho login") {
		t.Errorf("signed out: %d %s", code, te.stderr)
	}
}

func TestRenderNestedFields(t *testing.T) {
	var out strings.Builder
	c := &call{Env: &Env{Stdout: &out}}
	c.renderResult("", map[string]any{"tool_calls": 90, "stats": map[string]any{"p95_ms": 401.98, "calls": 96}}, nil)
	want := "stats:\n  calls: 96\n  p95 ms: 401.980\ntool calls: 90\n"
	if out.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
	}
}
