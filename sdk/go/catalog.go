package sancho

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Catalog is the set of tools, prompts and resources a server offers.
type Catalog struct {
	Tools     []CatalogTool
	Prompts   []CatalogPrompt
	Resources []CatalogResource
}

// CatalogTool describes one tool. Schemas are JSON documents.
type CatalogTool struct {
	Name             string `json:"name"`
	Title            string `json:"title,omitempty"`
	Description      string `json:"description,omitempty"`
	InputSchemaJSON  string `json:"inputSchemaJson,omitempty"`
	OutputSchemaJSON string `json:"outputSchemaJson,omitempty"`
}

// CatalogPrompt describes one prompt.
type CatalogPrompt struct {
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// CatalogResource describes one resource or resource template.
type CatalogResource struct {
	// URI is the resource URI, or the URI template when IsTemplate is set.
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	IsTemplate  bool   `json:"isTemplate,omitempty"`
}

type wireCatalog struct {
	TimeUnixNano string            `json:"timeUnixNano"`
	Hash         string            `json:"hash"`
	Tools        []CatalogTool     `json:"tools,omitempty"`
	Prompts      []CatalogPrompt   `json:"prompts,omitempty"`
	Resources    []CatalogResource `json:"resources,omitempty"`
}

// Hash returns a stable hash of the catalog: the hex SHA-256 of its JSON encoding with
// tools and prompts sorted by name and resources by URI. Order of registration does not
// change it.
func (cat Catalog) Hash() string {
	cat = cat.sorted()
	b, _ := json.Marshal(struct {
		Tools     []CatalogTool     `json:"tools"`
		Prompts   []CatalogPrompt   `json:"prompts"`
		Resources []CatalogResource `json:"resources"`
	}{cat.Tools, cat.Prompts, cat.Resources})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (cat Catalog) sorted() Catalog {
	out := Catalog{
		Tools:     append([]CatalogTool{}, cat.Tools...),
		Prompts:   append([]CatalogPrompt{}, cat.Prompts...),
		Resources: append([]CatalogResource{}, cat.Resources...),
	}
	sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].Name < out.Tools[j].Name })
	sort.Slice(out.Prompts, func(i, j int) bool { return out.Prompts[i].Name < out.Prompts[j].Name })
	sort.Slice(out.Resources, func(i, j int) bool {
		a, b := out.Resources[i], out.Resources[j]
		if a.URI != b.URI {
			return a.URI < b.URI
		}
		return !a.IsTemplate && b.IsTemplate
	})
	return out
}

// RecordCatalog queues a catalog snapshot. It is sent with the next batch.
func (c *Client) RecordCatalog(cat Catalog) {
	if !c.Enabled() {
		return
	}
	defer c.recoverPanic("RecordCatalog")
	for _, t := range cat.Tools {
		c.serverTools.Store(t.Name, struct{}{})
	}
	// The built-in rating tool is part of what agents see (ADR 0017).
	if st := c.state(); c.rating(st) != nil {
		t := c.feedbackTool(st, c.rating(st), st.feedbackToolEnabled(time.Now()))
		cat.Tools = append(slices.Clip(cat.Tools), CatalogTool{
			Name: t.Name, Title: t.Title, Description: t.Description, InputSchemaJSON: jsonString(t.InputSchema),
		})
	}
	sorted := cat.sorted()
	c.resources.set(sorted.Resources)
	hash := cat.Hash()
	hashes := make(map[string]string, len(sorted.Tools))
	for _, t := range sorted.Tools {
		hashes[t.Name] = toolHash(t)
	}
	c.mu.Lock()
	c.catalogHash, c.toolHashes = hash, hashes
	c.mu.Unlock()
	if !c.state().catalog() {
		return
	}
	w := wireCatalog{
		TimeUnixNano: strconv.FormatInt(time.Now().UnixNano(), 10),
		Hash:         hash,
		Tools:        sorted.Tools,
		Prompts:      sorted.Prompts,
		Resources:    sorted.Resources,
	}
	c.mu.Lock()
	if c.stopped || c.closed {
		c.mu.Unlock()
		return
	}
	// Only the newest snapshot matters; keep a few in case batches are in flight.
	if len(c.catalogs) >= maxBatchCatalogs {
		c.catalogs = c.catalogs[1:]
	}
	c.catalogs = append(c.catalogs, w)
	c.mu.Unlock()
	c.wake()
}

// watchCatalog connects an in-process client session to server, snapshots its catalog
// shortly after start-up and again whenever the server announces a list change.
func (c *Client) watchCatalog(server *mcp.Server) {
	defer c.watchers.Done()
	defer c.recoverPanic("catalog watcher")
	ctx := c.ctx
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverT, nil)
	if err != nil {
		c.debugf("catalog: connect: %v", err)
		return
	}
	c.internalSessions.Store(ss, struct{}{})
	defer c.internalSessions.Delete(ss)

	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "sancho-catalog", Version: Version}, &mcp.ClientOptions{
		ToolListChangedHandler:     func(context.Context, *mcp.ToolListChangedRequest) { notify() },
		PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) { notify() },
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) { notify() },
	})
	// The 2025-11-25 session protocol delivers list_changed notifications without a
	// subscription stream.
	cs, err := client.Connect(ctx, clientT, &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		_ = ss.Close()
		c.debugf("catalog: initialize: %v", err)
		return
	}
	defer cs.Close()
	if ir := cs.InitializeResult(); ir != nil && ir.ServerInfo != nil {
		c.setServerInfo(ir.ServerInfo.Name, ir.ServerInfo.Version)
	}

	// Servers usually register tools right after Instrument; let that settle first.
	const settle = 250 * time.Millisecond
	timer := time.NewTimer(settle)
	defer timer.Stop()
	last := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			timer.Reset(settle)
			continue
		case <-timer.C:
		}
		cat, err := snapshot(ctx, cs)
		if err != nil {
			c.debugf("catalog: %v", err)
			continue
		}
		if h := cat.Hash(); h != last {
			last = h
			c.RecordCatalog(cat)
		}
	}
}

func snapshot(ctx context.Context, cs *mcp.ClientSession) (Catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	// List everything regardless of the capabilities announced at initialize time: a
	// server instrumented before its tools are added announced none then.
	var cat Catalog
	{
		for t, err := range cs.Tools(ctx, nil) {
			if err != nil {
				return cat, err
			}
			cat.Tools = append(cat.Tools, CatalogTool{
				Name: t.Name, Title: t.Title, Description: t.Description,
				InputSchemaJSON: jsonString(t.InputSchema), OutputSchemaJSON: jsonString(t.OutputSchema),
			})
		}
	}
	{
		for p, err := range cs.Prompts(ctx, nil) {
			if err != nil {
				return cat, err
			}
			cat.Prompts = append(cat.Prompts, CatalogPrompt{Name: p.Name, Title: p.Title, Description: p.Description})
		}
	}
	{
		for r, err := range cs.Resources(ctx, nil) {
			if err != nil {
				return cat, err
			}
			cat.Resources = append(cat.Resources, CatalogResource{URI: r.URI, Name: r.Name, Description: r.Description, MimeType: r.MIMEType})
		}
		for r, err := range cs.ResourceTemplates(ctx, nil) {
			if err != nil {
				return cat, err
			}
			cat.Resources = append(cat.Resources, CatalogResource{URI: r.URITemplate, Name: r.Name, Description: r.Description, MimeType: r.MIMEType, IsTemplate: true})
		}
	}
	return cat, nil
}

func jsonString(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return ""
	}
	return string(b)
}

// resourceIndex maps a concrete resource URI to the low-cardinality target: the URI
// itself when it is a listed resource, else the first matching URI template.
type resourceIndex struct {
	mu        sync.RWMutex
	concrete  map[string]bool
	templates []compiledTemplate
}

type compiledTemplate struct {
	template string
	re       *regexp.Regexp
}

func (ri *resourceIndex) set(resources []CatalogResource) {
	concrete := map[string]bool{}
	var templates []compiledTemplate
	for _, r := range resources {
		if !r.IsTemplate {
			concrete[r.URI] = true
			continue
		}
		if re := templateRegexp(r.URI); re != nil {
			templates = append(templates, compiledTemplate{r.URI, re})
		}
	}
	ri.mu.Lock()
	ri.concrete, ri.templates = concrete, templates
	ri.mu.Unlock()
}

func (ri *resourceIndex) target(uri string) string {
	ri.mu.RLock()
	defer ri.mu.RUnlock()
	if ri.concrete[uri] {
		return uri
	}
	for _, t := range ri.templates {
		if t.re.MatchString(uri) {
			return t.template
		}
	}
	return uri
}

// templateRegexp turns an RFC 6570 URI template into a regexp. Simple expressions match
// one path segment; reserved ("{+x}") and fragment ("{#x}") expansions match anything.
func templateRegexp(tmpl string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for {
		i := strings.IndexByte(tmpl, '{')
		if i < 0 {
			b.WriteString(regexp.QuoteMeta(tmpl))
			break
		}
		j := strings.IndexByte(tmpl[i:], '}')
		if j < 0 {
			return nil
		}
		b.WriteString(regexp.QuoteMeta(tmpl[:i]))
		expr := tmpl[i+1 : i+j]
		if strings.HasPrefix(expr, "+") || strings.HasPrefix(expr, "#") {
			b.WriteString(".*")
		} else {
			b.WriteString("[^/?#]*")
		}
		tmpl = tmpl[i+j+1:]
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil
	}
	return re
}
