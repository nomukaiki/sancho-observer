package mcptools

import (
	"context"
	"encoding/json"
	"strings"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
)

var writeServers = &mcp.Annotations{ReadOnlyHint: mcp.Bool(false), DestructiveHint: mcp.Bool(false), IdempotentHint: mcp.Bool(false), OpenWorldHint: mcp.Bool(false)}

// connectGuide tells the agent what to do with an ingest token. It is part of the tool
// result so the steps can change (for example when SDKs ship) without changing the prompt
// people copy from the web app.
const connectGuide = `Store SANCHO_TOKEN as a secret in the MCP server's runtime environment (a git-ignored .env, the deployment's secret store or the MCP client config that launches the server). ` +
	`Never commit it and do not repeat it in full in chat; it is shown only once (create_ingest_token issues a new one). ` +
	`Set SANCHO_ENDPOINT next to it. List both names without values in the project's example env file, if it has one. ` +
	`The Sancho SDK in the MCP server reads these two variables and does nothing when SANCHO_TOKEN is unset. ` +
	`If the server does not use the SDK yet, add it for its language with one line where the server is created: ` +
	`TypeScript "npm install sancho-observer" then instrument(server); Python "pip install sancho-observer" then sancho_observer.instrument(server); ` +
	`Go "go get github.com/nomukaiki/sancho-observer/sdk/go@latest" then sancho.Instrument(server, nil); ` +
	`Rust "cargo add sancho-observer" then sancho_observer::instrument(handler, Default::default()); ` +
	`.NET "dotnet add package Sancho.Observer" then .WithSanchoObserver() on AddMcpServer(). ` +
	`Docs: https://github.com/nomukaiki/sancho-observer/tree/main/sdk`

func (t *tools) serverTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:  "register_server",
			Title: "Register an MCP server",
			Description: "Registers an MCP server in Sancho so it can send usage data, and returns its id and a new ingest token " +
				"(SANCHO_TOKEN, shown only once) with the collector address (SANCHO_ENDPOINT) to put in the MCP server's environment. " +
				"Call list_servers first: if the server is already registered, use create_ingest_token instead of registering it twice.",
			InputSchema: object(obj{
				"name": str("Display name, usually the MCP server's own name (serverInfo.name or package name). Max 200 characters."),
				"url":  str("Reference URL (optional), for example the repository's https URL or documentation."),
			}, "name"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.registerServer,
		},
		{
			Name:  "create_ingest_token",
			Title: "Create an ingest token",
			Description: "Issues a new ingest token for an MCP server that is already registered (for a new environment, or when the old token was lost). " +
				"Returns SANCHO_TOKEN (shown only once) and SANCHO_ENDPOINT. Existing tokens keep working; revoke them in the Sancho web app.",
			InputSchema: object(obj{
				"server_id": serverIDSchema,
				"name":      str(`Token label to tell tokens apart, for example "production" or "laptop". Optional.`),
			}, "server_id"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.createIngestToken,
		},
	}
}

func (t *tools) registerServer(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Name string `json:"name"`
		URL  string `json:"url,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Name) == "" {
		return nil, mcp.Errorf("name is required")
	}
	res, err := t.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: a.Name, Url: strings.TrimSpace(a.URL)}))
	if err != nil {
		return nil, apiErr(err)
	}
	s := res.Msg.GetServer()
	server := map[string]any{"id": s.GetId(), "name": s.GetName()}
	if s.GetUrl() != "" {
		server["url"] = s.GetUrl()
	}
	return t.tokenResult(map[string]any{"server": server}, s.GetId(), res.Msg.GetToken(), res.Msg.GetTokenSecret()), nil
}

func (t *tools) createIngestToken(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID string `json:"server_id"`
		Name     string `json:"name,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.ServerID == "" {
		return nil, mcp.Errorf("server_id is required; get it from list_servers")
	}
	name := strings.TrimSpace(a.Name)
	if name == "" {
		name = "agent"
	}
	res, err := t.servers.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: a.ServerID, Name: name}))
	if err != nil {
		return nil, apiErr(err)
	}
	return t.tokenResult(map[string]any{"server_id": a.ServerID}, a.ServerID, res.Msg.GetToken(), res.Msg.GetTokenSecret()), nil
}

func (t *tools) tokenResult(out map[string]any, serverID string, tok *monitorv1.IngestToken, secret string) map[string]any {
	env := map[string]string{"SANCHO_TOKEN": secret}
	if t.collectorURL != "" {
		env["SANCHO_ENDPOINT"] = t.collectorURL
	}
	out["env"] = env
	out["token"] = map[string]any{"id": tok.GetId(), "name": tok.GetName(), "prefix": tok.GetDisplayPrefix()}
	guide := connectGuide
	if t.collectorURL == "" {
		guide += " This Sancho does not know its collector's public address: ask the person for SANCHO_ENDPOINT."
	}
	out["next_steps"] = guide
	if t.publicURL != "" {
		out["dashboard_url"] = t.publicURL + "/#/servers/" + serverID + "/overview"
	}
	return out
}
