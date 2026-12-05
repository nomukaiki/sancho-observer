package sancho

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"
)

const (
	companionPath      = "/sancho.collector.v1.CollectorService/GetCompanionConfig"
	companionPollMin   = time.Minute
	companionPollMax   = time.Hour
	companionRetry     = 5 * time.Minute
	companionFirstWait = 0
)

// state returns the agent companion settings in effect.
func (c *Client) state() *companionState {
	if c == nil {
		return newCompanionState(0, companionConfig{}, captureOff, false)
	}
	if s := c.companion.Load(); s != nil {
		return s
	}
	return newCompanionState(0, companionConfig{}, c.cfg.capture, c.cfg.surveys)
}

// companionLoop fetches the agent companion settings at start-up and then whenever the
// collector asks to poll again, until Shutdown. It stops for good when the collector does
// not offer the settings (an older collector).
func (c *Client) companionLoop() {
	defer c.watchers.Done()
	defer c.recoverPanic("companion settings")
	timer := time.NewTimer(companionFirstWait)
	defer timer.Stop()
	force := false
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.companionKick:
			force = true
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		next, ok := c.refreshCompanion(force)
		if !ok {
			return
		}
		force = false
		timer.Reset(next)
	}
}

// refreshCompanion makes one fetch and returns when to poll again; ok is false when the
// collector has no agent companion settings. force asks for the settings even when the
// revision did not change (the server version became known).
func (c *Client) refreshCompanion(force bool) (next time.Duration, ok bool) {
	c.mu.Lock()
	stopped := c.stopped || c.closed
	res := c.resourceLocked()
	c.mu.Unlock()
	if stopped {
		return 0, false
	}
	known := c.state().revision
	if force {
		known = 0
	}
	body, _ := json.Marshal(companionConfigRequest{Resource: res, KnownRevision: strconv.FormatUint(known, 10)})
	ctx, cancel := context.WithTimeout(c.ctx, requestTimeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.endpoint+companionPath, bytes.NewReader(body))
	if err != nil {
		return companionRetry, false
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Connect-Protocol-Version", "1")
	hreq.Header.Set("Authorization", "Bearer "+c.cfg.token)
	hreq.Header.Set("User-Agent", sdkName+"/"+Version)
	hresp, err := c.cfg.httpClient.Do(hreq)
	if err != nil {
		c.debugf("companion settings fetch failed: %v", err)
		return companionRetry, true
	}
	defer hresp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(hresp.Body, 1<<20))
	if hresp.StatusCode != http.StatusOK {
		var cerr struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(data, &cerr)
		code := cerr.Code
		if code == "" {
			code = codeFromHTTP(hresp.StatusCode)
		}
		switch code {
		case "unimplemented":
			c.debugf("the collector has no agent companion settings; using local options only")
			return 0, false
		case "unauthenticated", "permission_denied":
			return 0, false
		}
		c.debugf("companion settings fetch failed: HTTP %d %s", hresp.StatusCode, code)
		return companionRetry, true
	}
	var r companionConfigResponse
	if err := json.Unmarshal(data, &r); err != nil {
		c.debugf("companion settings: bad response: %v", err)
		return companionRetry, true
	}
	if !r.NotModified {
		st := newCompanionState(uint64(r.Revision), r.Config, c.cfg.capture, c.cfg.surveys)
		c.companion.Store(st)
		c.debugf("applied companion settings revision %d", st.revision)
	}
	if r.PollAfterMs == 0 {
		return companionRetry, true
	}
	return min(max(time.Duration(r.PollAfterMs)*time.Millisecond, companionPollMin), companionPollMax), true
}

// toolHash is the hash of one tool's definition: the first 32 hex digits of the SHA-256 of
// the JSON array [name, title, description, inputSchemaJson, outputSchemaJson].
func toolHash(t CatalogTool) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]string{t.Name, t.Title, t.Description, t.InputSchemaJSON, t.OutputSchemaJSON})
	sum := sha256.Sum256(bytes.TrimRight(b.Bytes(), "\n"))
	return hex.EncodeToString(sum[:])[:32]
}

func (c *Client) hashes(tool string) (catalog, toolH string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	catalog = c.catalogHash
	if tool != "*" {
		toolH = c.toolHashes[tool]
	}
	return catalog, toolH
}
