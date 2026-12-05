package sancho

import (
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// answerFeedbackTool answers a call of the agent companion's feedback tool (ADR 0016)
// without passing it to the server. ok is false for every other request, and on any
// problem (the server then handles the call).
func (c *Client) answerFeedbackTool(req mcp.Request) (res mcp.Result, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			c.debugf("internal error in feedback tool: %v", r)
			res, ok = nil, false
		}
	}()
	if isNil(req) {
		return nil, false
	}
	p, isCall := req.GetParams().(*mcp.CallToolParamsRaw)
	if !isCall || p == nil {
		return nil, false
	}
	st := c.state()
	now := time.Now()
	if p.Name != st.toolName() || !st.feedbackToolEnabled(now) || c.serverHasTool(p.Name) {
		return nil, false
	}
	sessionKey, client, traceID := c.requestContext(req)
	fb, problem := c.surveys.answer(st, p.Arguments, surveyKey(sessionKey, traceID, client), now)
	if problem != "" {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: problem}}, IsError: true}, true
	}
	if fb != nil {
		fb.SessionKey = sessionKey
		if client != (ClientInfo{}) {
			ci := client
			fb.Client = &ci
		}
		fb.CatalogHash, fb.ToolHash = c.hashes(fb.Target)
		c.enqueueFeedback(fb)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: thanksText}}}, true
}

// companionResult adds the feedback tool to tools/list results and survey asks to tool
// results. It returns the result to send and the campaign whose ask it carries.
func (c *Client) companionResult(method string, req mcp.Request, res mcp.Result, eventID string) (out mcp.Result, survey string) {
	out = res
	defer func() {
		if r := recover(); r != nil {
			c.debugf("internal error in agent companion: %v", r)
			out, survey = res, ""
		}
	}()
	if isNil(res) || isNil(req) {
		return res, ""
	}
	st := c.state()
	now := time.Now()
	switch r := res.(type) {
	case *mcp.ListToolsResult:
		name := st.toolName()
		for _, t := range r.Tools {
			if t != nil {
				c.serverTools.Store(t.Name, struct{}{})
			}
		}
		if !st.feedbackToolEnabled(now) || c.serverHasTool(name) {
			return res, ""
		}
		if p, ok := req.GetParams().(*mcp.ListToolsParams); ok && p != nil && p.Cursor != "" {
			return res, "" // first page only
		}
		cp := *r
		cp.Tools = append(slices.Clip(r.Tools), &mcp.Tool{Name: name, Description: feedbackToolDescription, InputSchema: st.feedbackToolSchema()})
		return &cp, ""
	case *mcp.CallToolResult:
		if method != "tools/call" || r.NeedsInput() {
			return res, ""
		}
		p, ok := req.GetParams().(*mcp.CallToolParamsRaw)
		if !ok || p == nil || p.Name == "" {
			return res, ""
		}
		sessionKey, client, traceID := c.requestContext(req)
		ask, ok := c.surveys.onToolResult(st, surveyKey(sessionKey, traceID, client), p.Name, eventID, r.IsError, now)
		if !ok {
			return res, ""
		}
		cp := *r
		cp.Content = append(slices.Clip(r.Content), &mcp.TextContent{Text: ask.text})
		return &cp, ask.campaignID
	}
	return res, ""
}

func (c *Client) serverHasTool(name string) bool {
	_, ok := c.serverTools.Load(name)
	return ok
}

// requestContext returns the session key, client and trace id of a request, as recorded
// on its event.
func (c *Client) requestContext(req mcp.Request) (sessionKey string, client ClientInfo, traceID string) {
	if ri, ok := req.(requestInfo); ok && !isNil(req) {
		if ci := ri.ClientInfo(); ci != nil {
			client = ClientInfo{Name: ci.Name, Version: ci.Version, Title: ci.Title}
		}
	}
	http := false
	if extra := req.GetExtra(); extra != nil && extra.Header != nil {
		http = true
		sessionKey = extra.Header.Get("Mcp-Session-Id")
	}
	if sessionKey == "" {
		if s, ok := req.GetSession().(interface{ ID() string }); ok && !isNil(s) {
			sessionKey = s.ID()
		}
	}
	transport := c.cfg.transport
	if transport == "" && !http {
		transport = TransportStdio
	}
	if sessionKey == "" && transport == TransportStdio {
		sessionKey = c.instanceID
	}
	if params := req.GetParams(); !isNil(params) {
		if tp, ok := params.GetMeta()["traceparent"].(string); ok {
			traceID, _ = parseTraceparent(tp)
		}
	}
	return sessionKey, client, traceID
}

// surveyKey groups the calls of one agent for survey limits: the session key, else the
// trace id, else the client name.
func surveyKey(sessionKey, traceID string, client ClientInfo) string {
	switch {
	case sessionKey != "":
		return "s:" + sessionKey
	case traceID != "":
		return "t:" + traceID
	}
	return "c:" + client.Name
}
