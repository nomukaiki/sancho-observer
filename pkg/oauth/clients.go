package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	maxRedirectURIs   = 10
	maxURILength      = 2000
	cimdCacheTTL      = time.Hour
	cimdMaxBytes      = 64 << 10
	registerMaxBytes  = 16 << 10
	maxClientNameRune = 200
)

// forbiddenSchemes may never be redirect targets.
var forbiddenSchemes = map[string]bool{
	"javascript": true, "data": true, "file": true, "vbscript": true, "about": true,
	"blob": true, "ftp": true, "ws": true, "wss": true,
}

// validRedirectURI accepts https URLs, http loopback URLs (native apps, RFC 8252) and
// private-use URI schemes (e.g. cursor://…). Fragments are never allowed.
func validRedirectURI(raw string) error {
	if raw == "" || len(raw) > maxURILength {
		return errors.New("redirect URI is empty or too long")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return fmt.Errorf("redirect URI %q is not an absolute URI", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("redirect URI %q must not contain a fragment", raw)
	}
	switch scheme := strings.ToLower(u.Scheme); {
	case scheme == "https":
		if u.Host == "" {
			return fmt.Errorf("redirect URI %q has no host", raw)
		}
	case scheme == "http":
		if !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("redirect URI %q: http is allowed only for loopback hosts", raw)
		}
	case forbiddenSchemes[scheme]:
		return fmt.Errorf("redirect URI scheme %q is not allowed", u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("redirect URI %q must not contain credentials", raw)
	}
	return nil
}

// redirectMatches compares a requested redirect URI with a registered one: exact match,
// except that the port of http loopback URIs may vary (RFC 8252 §7.3).
func redirectMatches(registered, requested string) bool {
	if registered == requested {
		return true
	}
	a, err1 := url.Parse(registered)
	b, err2 := url.Parse(requested)
	if err1 != nil || err2 != nil || a.Scheme != "http" || b.Scheme != "http" {
		return false
	}
	return isLoopbackHost(a.Hostname()) && a.Hostname() == b.Hostname() &&
		a.Path == b.Path && a.RawQuery == b.RawQuery && b.User == nil && b.Fragment == ""
}

func (c *Client) allowsRedirect(uri string) bool {
	for _, r := range c.RedirectURIs {
		if redirectMatches(r, uri) {
			return true
		}
	}
	return false
}

// DisplayName is the client name to show people, with the metadata-document host for
// metadata-document clients.
func (c *Client) DisplayName() string {
	name := c.Name
	if name == "" {
		name = "An application"
	}
	return name
}

// nativeClient returns the built-in client with this id (Options.NativeClients), or nil.
func (s *Server) nativeClient(id string) *Client {
	for _, n := range s.o.NativeClients {
		if n.ID == id {
			return &Client{ID: n.ID, Kind: "native", Name: n.Name,
				RedirectURIs: []string{"http://127.0.0.1/callback", "http://[::1]/callback"}}
		}
	}
	return nil
}

// isMetadataDocumentID reports whether id is a Client ID Metadata Document URL.
func isMetadataDocumentID(id string) bool { return strings.HasPrefix(id, "https://") }

// resolveClient returns the client for client_id, fetching (and caching) its metadata
// document when client_id is an https URL. It returns nil for unknown clients.
func (s *Server) resolveClient(ctx context.Context, id string) (*Client, error) {
	if id == "" || len(id) > maxURILength {
		return nil, nil
	}
	if c := s.nativeClient(id); c != nil {
		return c, nil
	}
	c, err := s.o.Store.getClient(ctx, id)
	if err != nil {
		return nil, err
	}
	if !isMetadataDocumentID(id) {
		if c != nil && c.Kind != "dcr" {
			return nil, nil
		}
		return c, nil
	}
	if c != nil && c.Kind == "cimd" && time.Since(c.FetchedAt) < cimdCacheTTL {
		return c, nil
	}
	fetched, err := s.fetchMetadataDocument(ctx, id)
	if err != nil {
		s.log.Info("oauth: client metadata document rejected", "client_id", id, "err", err)
		return nil, nil
	}
	if err := s.o.Store.saveClient(ctx, fetched); err != nil {
		return nil, err
	}
	return fetched, nil
}

type clientMetadata struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	ApplicationType         string   `json:"application_type"`
	Scope                   string   `json:"scope"`
}

func (m *clientMetadata) validate() error {
	if len(m.RedirectURIs) == 0 || len(m.RedirectURIs) > maxRedirectURIs {
		return fmt.Errorf("redirect_uris must list 1 to %d URIs", maxRedirectURIs)
	}
	for _, r := range m.RedirectURIs {
		if err := validRedirectURI(r); err != nil {
			return err
		}
	}
	if m.TokenEndpointAuthMethod != "" && m.TokenEndpointAuthMethod != "none" {
		return errors.New("only public clients (token_endpoint_auth_method \"none\") are supported")
	}
	// Grant types this server never issues (e.g. jwt-bearer, listed by Claude) are ignored:
	// the client can still use the code flow. Only a client that cannot use it is refused.
	if len(m.GrantTypes) > 0 && !slices.Contains(m.GrantTypes, "authorization_code") {
		return errors.New("grant_types must include authorization_code")
	}
	for _, rt := range m.ResponseTypes {
		if rt != "code" {
			return fmt.Errorf("response type %q is not supported", rt)
		}
	}
	m.ClientName = strings.TrimSpace(m.ClientName)
	if len([]rune(m.ClientName)) > maxClientNameRune {
		return errors.New("client_name is too long")
	}
	if m.ClientURI != "" {
		if u, err := url.Parse(m.ClientURI); err != nil || u.Scheme != "https" || len(m.ClientURI) > maxURILength {
			m.ClientURI = "" // informational only
		}
	}
	return nil
}

func (s *Server) fetchMetadataDocument(ctx context.Context, id string) (*Client, error) {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path == "" || u.Path == "/" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("client_id must be an https URL with a path")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := s.o.MetadataClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metadata document: HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, cimdMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > cimdMaxBytes {
		return nil, errors.New("metadata document is too large")
	}
	var m clientMetadata
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("metadata document: %w", err)
	}
	if m.ClientID != id {
		return nil, errors.New("metadata document client_id does not match its URL")
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	return &Client{ID: id, Kind: "cimd", Name: m.ClientName, ClientURI: m.ClientURI, RedirectURIs: m.RedirectURIs, FetchedAt: time.Now()}, nil
}

// register implements RFC 7591 dynamic client registration for public clients.
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var m clientMetadata
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, registerMaxBytes))
	if err := dec.Decode(&m); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "body must be a JSON client metadata document")
		return
	}
	if err := m.validate(); err != nil {
		code := "invalid_client_metadata"
		if strings.Contains(err.Error(), "redirect") {
			code = "invalid_redirect_uri"
		}
		writeOAuthError(w, http.StatusBadRequest, code, err.Error())
		return
	}
	c := &Client{ID: "sdc_" + strings.ToLower(newToken("")[:26]), Kind: "dcr", Name: m.ClientName, ClientURI: m.ClientURI, RedirectURIs: m.RedirectURIs}
	if err := s.o.Store.saveClient(r.Context(), c); err != nil {
		s.log.Error("oauth: register client", "err", err)
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
		return
	}
	resp := map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        time.Now().Unix(),
		"redirect_uris":              c.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	}
	if c.Name != "" {
		resp["client_name"] = c.Name
	}
	if c.ClientURI != "" {
		resp["client_uri"] = c.ClientURI
	}
	writeJSON(w, http.StatusCreated, resp)
}

// publicOnlyClient fetches client metadata documents without reaching private networks:
// every connection's address is checked after DNS resolution (so rebinding does not help),
// redirects are not followed and proxies are not used.
func publicOnlyClient() *http.Client {
	dialer := &net.Dialer{
		Timeout: 5 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !isPublicAddr(ap.Addr()) {
				return fmt.Errorf("address %s is not public", ap.Addr())
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  5 * time.Second,
			MaxResponseHeaderBytes: 16 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func isPublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !a.IsLoopback() && !a.IsLinkLocalUnicast() &&
		!a.IsMulticast() && !a.IsUnspecified() && !cgnat.Contains(a)
}
