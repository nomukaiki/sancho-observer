package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/zalando/go-keyring"
)

// DefaultURL is the Sancho the CLI signs in to when neither --url, SANCHO_URL nor the
// profile names one. Empty in source; a build may set it with
// -ldflags "-X github.com/nomukaiki/sancho-observer/pkg/cli.DefaultURL=https://…".
var DefaultURL = ""

// Config is the CLI's non-secret settings (config.json in the config directory).
type Config struct {
	DefaultProfile string              `json:"default_profile,omitempty"`
	Profiles       map[string]*Profile `json:"profiles,omitempty"`
}

// Profile is one account on one Sancho deployment. Its tokens are in the credential store,
// never here.
type Profile struct {
	URL      string `json:"url,omitempty"`
	Server   string `json:"server,omitempty"` // default --server (id)
	Account  string `json:"account,omitempty"`
	Provider string `json:"provider,omitempty"`
	OrgID    string `json:"org_id,omitempty"`
	OrgName  string `json:"org_name,omitempty"`
}

var profileNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func validProfileName(n string) error {
	if !profileNameRe.MatchString(n) {
		return fmt.Errorf("invalid profile name %q: use letters, digits, '.', '_' and '-'", n)
	}
	return nil
}

func (e *Env) configPath() string { return filepath.Join(e.ConfigDir, "config.json") }

func (e *Env) loadConfig() (*Config, error) {
	c := &Config{Profiles: map[string]*Profile{}}
	b, err := os.ReadFile(e.configPath())
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %v (fix or delete it)", e.configPath(), err)
	}
	if c.Profiles == nil {
		c.Profiles = map[string]*Profile{}
	}
	return c, nil
}

func (e *Env) saveConfig(c *Config) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(e.configPath(), append(b, '\n'), 0o600)
}

// writeFileAtomic writes data to path through a temporary file in the same directory, so a
// crash never leaves a half-written file, with the given permissions.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Credentials are the OAuth tokens of a profile.
type Credentials struct {
	URL          string    `json:"url"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	Scope        string    `json:"scope,omitempty"`
}

// Keyring is the OS credential store (macOS Keychain, libsecret on Linux, Windows Credential
// Manager). ErrNotFound reports a missing item.
type Keyring interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
	Delete(service, user string) error
}

// ErrNotFound is returned by Keyring.Get for a missing item.
var ErrNotFound = keyring.ErrNotFound

// SystemKeyring is the OS credential store.
type SystemKeyring struct{}

func (SystemKeyring) Get(s, u string) (string, error) { return keyring.Get(s, u) }
func (SystemKeyring) Set(s, u, v string) error        { return keyring.Set(s, u, v) }
func (SystemKeyring) Delete(s, u string) error        { return keyring.Delete(s, u) }

const keyringService = "sancho-cli"

func (e *Env) credentialsFile(profile string) string {
	return filepath.Join(e.ConfigDir, "credentials-"+profile+".json")
}

// saveCredentials stores the tokens in the keychain, or, when there is none, in a file only
// the user can read (with a warning).
func (e *Env) saveCredentials(profile string, c *Credentials) error {
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := e.Keyring.Set(keyringService, profile, string(b)); err == nil {
		_ = os.Remove(e.credentialsFile(profile)) // an older fallback file
		return nil
	} else {
		e.verbosef("keychain unavailable: %v", err)
	}
	path := e.credentialsFile(profile)
	if err := writeFileAtomic(path, b, 0o600); err != nil {
		return err
	}
	e.warnf("No system keychain is available, so your sign-in is stored in %s (readable only by you).", path)
	return nil
}

// loadCredentials returns the profile's tokens, or nil when it is not signed in.
func (e *Env) loadCredentials(profile string) (*Credentials, error) {
	raw, err := e.Keyring.Get(keyringService, profile)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			e.verbosef("keychain unavailable: %v", err)
		}
		b, ferr := os.ReadFile(e.credentialsFile(profile))
		if errors.Is(ferr, fs.ErrNotExist) {
			return nil, nil
		}
		if ferr != nil {
			return nil, ferr
		}
		raw = string(b)
	}
	c := &Credentials{}
	if err := json.Unmarshal([]byte(raw), c); err != nil || c.RefreshToken == "" {
		return nil, nil // unreadable: treat as signed out
	}
	return c, nil
}

func (e *Env) deleteCredentials(profile string) {
	if err := e.Keyring.Delete(keyringService, profile); err != nil && !errors.Is(err, ErrNotFound) {
		e.verbosef("keychain: %v", err)
	}
	_ = os.Remove(e.credentialsFile(profile))
}

// normalizeURL turns "sancho.example.com" or "https://sancho.example.com/" into an origin.
func normalizeURL(u string) (string, error) {
	u = strings.TrimSpace(u)
	if u == "" {
		return "", nil
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	u = strings.TrimSuffix(u, "/")
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://localhost") && !strings.HasPrefix(u, "http://127.0.0.1") {
		return "", fmt.Errorf("--url must be https (http only for localhost): %s", u)
	}
	if strings.Count(u, "/") > 2 {
		return "", fmt.Errorf("--url must be the web app's origin without a path, for example https://sancho.example.com")
	}
	return u, nil
}
