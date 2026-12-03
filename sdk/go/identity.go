package sancho

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Identity is the end user and customer account behind a request, as known to the MCP
// server (for example from its own OAuth). MCP carries no user identity, so the SDK never
// fills it in on its own: set it with [Options.Identify] or [SetIdentity].
//
// UserID and AccountID are hashed before they leave the process unless
// [Options.HashIdentities] is false (see [HashIdentity]). Traits are sent as they are: keep
// them low-cardinality (plan, region, role) and free of personal data.
type Identity struct {
	// UserID is a stable id of the end user (not an e-mail address if you can avoid it).
	UserID string
	// AccountID is the customer account, tenant, workspace or organization of the user.
	AccountID string
	// Traits are at most 8 low-cardinality labels, e.g. {"plan": "pro"}.
	Traits map[string]string
}

// Limits of the collector (ADR 0012).
const (
	maxIdentityLen = 128
	maxTraits      = 8
	maxTraitKey    = 64
	maxTraitValue  = 128
	hashLen        = 32 // hex characters (128 bits)
)

// HashIdentity returns the pseudonymous form of a user or account id that the SDK sends by
// default: the first 32 hex characters of HMAC-SHA256(salt, id), or of SHA-256(id) without
// a salt. All Sancho SDKs compute the same value, so a server written in several languages
// counts each user once. The id is trimmed first; an empty id stays empty.
func HashIdentity(id, salt string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	var sum []byte
	if salt != "" {
		m := hmac.New(sha256.New, []byte(salt))
		m.Write([]byte(id))
		sum = m.Sum(nil)
	} else {
		s := sha256.Sum256([]byte(id))
		sum = s[:]
	}
	return hex.EncodeToString(sum)[:hashLen]
}

type identityKey struct{}

// identityHolder collects what handlers set with SetIdentity during one request.
type identityHolder struct {
	mu sync.Mutex
	id Identity
}

// SetIdentity attaches identity to the request whose handler received ctx (a tool,
// prompt or resource handler, or anything called with its context). Non-empty fields
// override those returned by [Options.Identify]; traits are merged. Outside an
// instrumented request, or when the client is disabled, it does nothing.
func SetIdentity(ctx context.Context, identity Identity) {
	if ctx == nil {
		return
	}
	h, _ := ctx.Value(identityKey{}).(*identityHolder)
	if h == nil {
		return
	}
	h.mu.Lock()
	h.id = mergeIdentity(h.id, identity)
	h.mu.Unlock()
}

func withIdentityHolder(ctx context.Context) (context.Context, *identityHolder) {
	h := &identityHolder{}
	return context.WithValue(ctx, identityKey{}, h), h
}

func (h *identityHolder) get() Identity {
	if h == nil {
		return Identity{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.id
}

// mergeIdentity returns base with the non-empty fields of over applied.
func mergeIdentity(base, over Identity) Identity {
	if strings.TrimSpace(over.UserID) != "" {
		base.UserID = over.UserID
	}
	if strings.TrimSpace(over.AccountID) != "" {
		base.AccountID = over.AccountID
	}
	if len(over.Traits) > 0 {
		t := make(map[string]string, len(base.Traits)+len(over.Traits))
		for k, v := range base.Traits {
			t[k] = v
		}
		for k, v := range over.Traits {
			t[k] = v
		}
		base.Traits = t
	}
	return base
}

// resolveIdentity calls Options.Identify, recovering from panics.
func (c *Client) resolveIdentity(ctx context.Context, req mcp.Request) (id Identity) {
	if c.cfg.identify == nil {
		return Identity{}
	}
	defer func() {
		if r := recover(); r != nil {
			c.debugf("Identify panicked: %v", r)
			id = Identity{}
		}
	}()
	return c.cfg.identify(ctx, req)
}

// wireIdentity normalizes ids and traits to the collector's limits and hashes the ids
// unless hashing is turned off.
func wireIdentity(userID, accountID string, traits map[string]string, hash bool, salt string) (string, string, map[string]string) {
	norm := func(id string) string {
		id = strings.TrimSpace(id)
		if id == "" {
			return ""
		}
		if hash {
			return HashIdentity(id, salt)
		}
		return truncateString(id, maxIdentityLen)
	}
	return norm(userID), norm(accountID), wireTraits(traits)
}

func wireTraits(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := map[string]string{}
	for _, k := range keys {
		if len(out) >= maxTraits {
			break
		}
		v := strings.TrimSpace(in[k])
		if v == "" {
			continue
		}
		out[truncateString(strings.TrimSpace(k), maxTraitKey)] = truncateString(v, maxTraitValue)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
