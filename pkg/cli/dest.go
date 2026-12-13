package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/nacl/box"
	"golang.org/x/oauth2/google"
)

// destination is where --to writes a new token, from inside the process: the token never
// reaches the terminal. prepare runs before the token is created, so a destination that
// can't work (no credentials, no access) fails before a token exists.
type destination interface {
	describe() string
	prepare(ctx context.Context) error
	write(ctx context.Context, secret string) error
}

var (
	gcpNameRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$|^[0-9]+$`)
	gcpSecretRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
	ghNameRe     = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	ghSecretRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	destinations = "gcp-secret:<project>/<secret>, github-secret:<owner>/<repo>/<NAME> or env-file:<path>"
)

func parseDestination(spec string, env *Env) (destination, error) {
	kind, rest, ok := strings.Cut(spec, ":")
	if !ok || rest == "" {
		return nil, usagef("--to %q: use %s", spec, destinations)
	}
	switch kind {
	case "gcp-secret":
		project, secret, ok := strings.Cut(rest, "/")
		if !ok || !gcpNameRe.MatchString(project) || !gcpSecretRe.MatchString(secret) {
			return nil, usagef("--to gcp-secret:<project>/<secret>, e.g. gcp-secret:my-project/sancho-token (got %q)", rest)
		}
		return &gcpSecret{env: env, project: project, secret: secret}, nil
	case "github-secret":
		parts := strings.Split(rest, "/")
		if len(parts) != 3 || !ghNameRe.MatchString(parts[0]) || !ghNameRe.MatchString(parts[1]) || !ghSecretRe.MatchString(parts[2]) || strings.HasPrefix(strings.ToUpper(parts[2]), "GITHUB_") {
			return nil, usagef("--to github-secret:<owner>/<repo>/<NAME>, e.g. github-secret:acme/issues-mcp/SANCHO_TOKEN (NAME: letters, digits, _; not starting with GITHUB_)")
		}
		return &githubSecret{env: env, owner: parts[0], repo: parts[1], name: parts[2]}, nil
	case "env-file":
		return &envFile{env: env, path: rest, name: "SANCHO_TOKEN"}, nil
	}
	return nil, usagef("--to: unknown destination %q; use %s", kind, destinations)
}

// httpError summarizes an API error response (without the body, which may echo input).
func httpError(res *http.Response, hint map[int]string) error {
	if h, ok := hint[res.StatusCode]; ok {
		return errors.New(h)
	}
	return fmt.Errorf("HTTP %s", res.Status)
}

// Google Secret Manager.

type gcpSecret struct {
	env             *Env
	project, secret string
	token           string
}

func (g *gcpSecret) describe() string {
	return fmt.Sprintf("Secret Manager secret %s in project %s", g.secret, g.project)
}

func (g *gcpSecret) base() string {
	if g.env.GCPSecretManagerURL != "" {
		return strings.TrimSuffix(g.env.GCPSecretManagerURL, "/")
	}
	return "https://secretmanager.googleapis.com"
}

func (g *gcpSecret) prepare(ctx context.Context) error {
	get := g.env.GCPToken
	if get == nil {
		get = func(ctx context.Context) (string, error) {
			creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
			if err != nil {
				return "", errors.New("no Google Application Default Credentials; run: gcloud auth application-default login")
			}
			t, err := creds.TokenSource.Token()
			if err != nil {
				return "", fmt.Errorf("Application Default Credentials did not give a token (%v); run: gcloud auth application-default login", err)
			}
			return t.AccessToken, nil
		}
	}
	tok, err := get(ctx)
	if err != nil {
		return err
	}
	// No pre-check of the secret: secretVersionAdder, the least privilege for this, can't
	// read it. If adding the version fails, the new token is revoked again.
	g.token = tok
	return nil
}

func (g *gcpSecret) write(ctx context.Context, secret string) error {
	data := []byte(secret)
	body, _ := json.Marshal(map[string]any{"payload": map[string]string{
		"data":       base64.StdEncoding.EncodeToString(data),
		"dataCrc32c": strconv.FormatUint(uint64(crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))), 10),
	}})
	req, _ := http.NewRequestWithContext(ctx, "POST", fmt.Sprintf("%s/v1/projects/%s/secrets/%s:addVersion", g.base(), g.project, g.secret), bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := g.env.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("can't reach Secret Manager: %v", err)
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		return httpError(res, map[int]string{
			404: fmt.Sprintf("the secret does not exist; create it first: gcloud secrets create %s --project %s --replication-policy=automatic", g.secret, g.project),
			403: fmt.Sprintf("your Google account can't add versions to this secret; it needs roles/secretmanager.secretVersionAdder on it (project %s)", g.project),
			401: "Application Default Credentials were refused; run: gcloud auth application-default login",
		})
	}
	return nil
}

// GitHub Actions repository secret.

type githubSecret struct {
	env               *Env
	owner, repo, name string
	token, keyID      string
	key               [32]byte
}

func (g *githubSecret) describe() string {
	return fmt.Sprintf("GitHub Actions secret %s of %s/%s", g.name, g.owner, g.repo)
}

func (g *githubSecret) base() string {
	if g.env.GitHubAPIURL != "" {
		return strings.TrimSuffix(g.env.GitHubAPIURL, "/")
	}
	if u := g.env.Getenv("GITHUB_API_URL"); u != "" {
		return strings.TrimSuffix(u, "/")
	}
	return "https://api.github.com"
}

func (g *githubSecret) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, g.base()+path, r)
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return g.env.HTTP.Do(req)
}

func (g *githubSecret) prepare(ctx context.Context) error {
	g.token = strings.TrimSpace(g.env.Getenv("GH_TOKEN"))
	if g.token == "" {
		g.token = strings.TrimSpace(g.env.Getenv("GITHUB_TOKEN"))
	}
	if g.token == "" && g.env.Run != nil {
		if out, err := g.env.Run(ctx, "gh", "auth", "token"); err == nil {
			g.token = strings.TrimSpace(out)
		}
	}
	if g.token == "" {
		return errors.New("no GitHub credentials: set GH_TOKEN (a token that can write the repository's secrets) or sign in with: gh auth login")
	}
	res, err := g.do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/actions/secrets/public-key", g.owner, g.repo), nil)
	if err != nil {
		return fmt.Errorf("can't reach GitHub: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return httpError(res, map[int]string{
			404: "repository not found, or your GitHub token can't manage its secrets (it needs the \"Secrets: write\" permission)",
			403: "your GitHub token can't manage this repository's secrets (it needs the \"Secrets: write\" permission)",
			401: "GitHub refused the token; sign in again with gh auth login or set GH_TOKEN",
		})
	}
	var pk struct {
		KeyID string `json:"key_id"`
		Key   string `json:"key"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&pk); err != nil {
		return fmt.Errorf("unexpected answer from GitHub: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(pk.Key)
	if err != nil || len(raw) != 32 || pk.KeyID == "" {
		return errors.New("unexpected public key from GitHub")
	}
	copy(g.key[:], raw)
	g.keyID = pk.KeyID
	return nil
}

func (g *githubSecret) write(ctx context.Context, secret string) error {
	// GitHub requires secrets sealed with the repository's public key (libsodium sealed box).
	sealed, err := box.SealAnonymous(nil, []byte(secret), &g.key, rand.Reader)
	if err != nil {
		return err
	}
	res, err := g.do(ctx, "PUT", fmt.Sprintf("/repos/%s/%s/actions/secrets/%s", g.owner, g.repo, g.name),
		map[string]string{"encrypted_value": base64.StdEncoding.EncodeToString(sealed), "key_id": g.keyID})
	if err != nil {
		return fmt.Errorf("can't reach GitHub: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 201 && res.StatusCode != 204 {
		return httpError(res, nil)
	}
	return nil
}

// A dotenv file.

type envFile struct {
	env        *Env
	path, name string
}

func (f *envFile) describe() string { return f.path + " (" + f.name + ")" }

func (f *envFile) prepare(ctx context.Context) error {
	if st, err := os.Stat(f.path); err == nil && st.IsDir() {
		return errors.New("it is a directory")
	}
	dir := filepath.Dir(f.path)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("directory %s does not exist", dir)
	}
	// A token in a file git would commit is a leak waiting to happen.
	if f.env.Run != nil {
		if out, err := f.env.Run(ctx, "git", "-C", dir, "rev-parse", "--is-inside-work-tree"); err == nil && strings.TrimSpace(out) == "true" {
			if _, err := f.env.Run(ctx, "git", "-C", dir, "check-ignore", "-q", filepath.Base(f.path)); err != nil {
				f.env.warnf("%s is not ignored by git. Add it to .gitignore so the token is never committed.", f.path)
			}
		}
	}
	return nil
}

func (f *envFile) write(_ context.Context, secret string) error {
	var lines []string
	if b, err := os.ReadFile(f.path); err == nil {
		lines = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entry := f.name + "=" + secret
	replaced := false
	for i, l := range lines {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "export "))
		if strings.HasPrefix(t, f.name+"=") {
			if strings.HasPrefix(strings.TrimSpace(l), "export ") {
				lines[i] = "export " + entry
			} else {
				lines[i] = entry
			}
			replaced = true
		}
	}
	if !replaced {
		if len(lines) == 1 && lines[0] == "" {
			lines = nil
		}
		lines = append(lines, entry)
	}
	return writeFileAtomic(f.path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}
