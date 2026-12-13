package mcptools

import (
	"context"
	"encoding/json"
	"strings"

	"connectrpc.com/connect"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
	"github.com/nomukaiki/sancho-observer/pkg/mcp"
	"github.com/nomukaiki/sancho-observer/pkg/oauth"
)

var writeServers = &mcp.Annotations{ReadOnlyHint: mcp.Bool(false), DestructiveHint: mcp.Bool(false), IdempotentHint: mcp.Bool(false), OpenWorldHint: mcp.Bool(false)}

// CLIPackage is the npm package of the sancho command-line tool (binary "sancho").
const CLIPackage = "sancho-cli"

// sdkGuide is how to add the SDK, part of the tool results so the steps can change (for
// example when SDKs ship) without changing the prompt people copy from the web app.
const sdkGuide = `The Sancho SDK in the MCP server reads SANCHO_TOKEN and SANCHO_ENDPOINT and does nothing when SANCHO_TOKEN is unset. ` +
	`If the server does not use the SDK yet, add it for its language with one line where the server is created: ` +
	`TypeScript "npm install sancho-observer" then instrument(server); Python "pip install sancho-observer" then sancho_observer.instrument(server); ` +
	`Go "go get github.com/nomukaiki/sancho-observer/sdk/go@latest" then sancho.Instrument(server, nil); ` +
	`Rust "cargo add sancho-observer" then sancho_observer::instrument(handler, Default::default()); ` +
	`.NET "dotnet add package Sancho.Observer" then .WithSanchoObserver() on AddMcpServer(). ` +
	`Docs: https://github.com/nomukaiki/sancho-observer/tree/main/sdk`

// cliGuide explains the commands returned instead of a token (ADR 0021): the token goes from
// Sancho straight into the secret store and never passes through the conversation.
const cliGuide = `No token was created: ingest tokens are not shown to the model. ` +
	`The person (or you, in a terminal on their machine) creates one with the sancho command-line tool, which writes it straight into the server's secret store: ` +
	`pick the command in "commands" that matches where the MCP server's environment lives (Google Secret Manager, a GitHub Actions secret, a git-ignored .env file, or a pipe into any other secret store's CLI) and fill in the placeholders. ` +
	`Run "login" once first; it opens the browser to sign in. ` +
	`Never ask the person to paste the token into the chat. Set SANCHO_ENDPOINT (not secret) next to SANCHO_TOKEN, and list both names without values in the project's example env file, if it has one. `

// connectGuide is for results that carry the token (return_token).
const connectGuide = `Store SANCHO_TOKEN as a secret in the MCP server's runtime environment (a git-ignored .env, the deployment's secret store or the MCP client config that launches the server). ` +
	`Never commit it and do not repeat it in full in chat; it is shown only once (create_ingest_token issues a new one). ` +
	`Set SANCHO_ENDPOINT next to it. List both names without values in the project's example env file, if it has one. `

var returnTokenSchema = obj{"type": "boolean", "description": "Return the new ingest token itself (SANCHO_TOKEN) in this result. " +
	"Default false: no token is created and the result has sancho command-line commands that put a new token straight into a secret store, so it never appears in the conversation. " +
	"Set it only when the person explicitly asked for the token here and nothing can run those commands. Needs the tokens:write scope."}

func (t *tools) serverTools() []mcp.Tool {
	return []mcp.Tool{
		{
			Name:  "register_server",
			Title: "Register an MCP server",
			Description: "Registers an MCP server in Sancho so it can send usage data. Returns its id, the collector address (SANCHO_ENDPOINT) " +
				"and the sancho command-line commands that create its ingest token (SANCHO_TOKEN) and write it straight into the server's secret store. " +
				"Call list_servers first: if the server is already registered, use create_ingest_token instead of registering it twice.",
			InputSchema: object(obj{
				"name":         str("Display name, usually the MCP server's own name (serverInfo.name or package name). Max 200 characters."),
				"url":          str("Reference URL (optional), for example the repository's https URL or documentation."),
				"return_token": returnTokenSchema,
			}, "name"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.registerServer,
		},
		{
			Name:  "create_ingest_token",
			Title: "Create an ingest token",
			Description: "Gives the exact sancho command-line commands that create a new ingest token for a registered MCP server and write it straight into a secret store " +
				"(Google Secret Manager, a GitHub Actions secret, a .env file or any secret store's CLI), so the token never appears in the conversation. " +
				"Use it for a new environment, or when the old token was lost. Existing tokens keep working; `sancho tokens revoke` or the web app revokes them.",
			InputSchema: object(obj{
				"server_id":    serverIDSchema,
				"name":         str(`Token label to tell tokens apart, for example "production" or "laptop". Optional.`),
				"return_token": returnTokenSchema,
			}, "server_id"),
			Annotations: writeServers, Scope: ScopeServersWrite, Handler: t.createIngestToken,
		},
	}
}

// requireTokensScope refuses return_token for OAuth grants without tokens:write, before
// anything is created.
func requireTokensScope(ctx context.Context) error {
	if g, ok := oauth.GrantFrom(ctx); ok && !g.HasScope(ScopeTokensWrite) {
		return mcp.Errorf("insufficient_scope: return_token needs the %s scope, which this connection was not granted. "+
			"Leave return_token unset to get the sancho commands that create the token instead", ScopeTokensWrite)
	}
	return nil
}

func (t *tools) registerServer(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		Name        string `json:"name"`
		URL         string `json:"url,omitempty"`
		ReturnToken bool   `json:"return_token,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if strings.TrimSpace(a.Name) == "" {
		return nil, mcp.Errorf("name is required")
	}
	if a.ReturnToken {
		if err := requireTokensScope(ctx); err != nil {
			return nil, err
		}
	}
	res, err := t.servers.CreateServer(ctx, connect.NewRequest(&monitorv1.CreateServerRequest{Name: a.Name, Url: strings.TrimSpace(a.URL), WithoutToken: !a.ReturnToken}))
	if err != nil {
		return nil, apiErr(err)
	}
	s := res.Msg.GetServer()
	server := map[string]any{"id": s.GetId(), "name": s.GetName()}
	if s.GetUrl() != "" {
		server["url"] = s.GetUrl()
	}
	out := map[string]any{"server": server}
	if !a.ReturnToken {
		return t.commandResult(out, s.GetId(), "production"), nil
	}
	return t.tokenResult(out, s.GetId(), res.Msg.GetToken(), res.Msg.GetTokenSecret()), nil
}

func (t *tools) createIngestToken(ctx context.Context, args json.RawMessage) (any, error) {
	var a struct {
		ServerID    string `json:"server_id"`
		Name        string `json:"name,omitempty"`
		ReturnToken bool   `json:"return_token,omitempty"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	if a.ServerID == "" {
		return nil, mcp.Errorf("server_id is required; get it from list_servers")
	}
	name := strings.TrimSpace(a.Name)
	if !a.ReturnToken {
		// Check the server exists (and belongs to the caller's organization) before handing
		// out commands for it.
		if _, err := t.servers.GetServer(ctx, connect.NewRequest(&monitorv1.GetServerRequest{Id: a.ServerID})); err != nil {
			return nil, apiErr(err)
		}
		if name == "" {
			name = "production"
		}
		return t.commandResult(map[string]any{"server_id": a.ServerID}, a.ServerID, name), nil
	}
	if err := requireTokensScope(ctx); err != nil {
		return nil, err
	}
	if name == "" {
		name = "agent"
	}
	res, err := t.servers.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: a.ServerID, Name: name}))
	if err != nil {
		return nil, apiErr(err)
	}
	return t.tokenResult(map[string]any{"server_id": a.ServerID}, a.ServerID, res.Msg.GetToken(), res.Msg.GetTokenSecret()), nil
}

// TokenCommands returns the sancho commands that create an ingest token for a server and
// write it into a secret store, with placeholders in capitals. origin is the Sancho web
// app's origin ("" if unknown). The web app and the MCP tools show the same commands.
func TokenCommands(origin, serverID, name string) map[string]string {
	sancho := "npx " + CLIPackage
	create := sancho + " tokens create --server " + serverID + " --name " + shellQuote(name)
	login := sancho + " login"
	if origin != "" {
		login += " --url " + origin
	}
	return map[string]string{
		"login":         login,
		"gcp_secret":    create + " --to gcp-secret:PROJECT/SECRET",
		"github_secret": create + " --to github-secret:OWNER/REPO/SANCHO_TOKEN",
		"env_file":      create + " --to env-file:.env",
		"pipe":          create + " | gcloud secrets versions add SECRET --data-file=- --project PROJECT",
	}
}

// shellQuote quotes s for POSIX shells unless it is plainly safe.
func shellQuote(s string) string {
	safe := s != ""
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.:/@", c)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (t *tools) commandResult(out map[string]any, serverID, name string) map[string]any {
	if t.collectorURL != "" {
		out["env"] = map[string]string{"SANCHO_ENDPOINT": t.collectorURL}
	}
	out["commands"] = TokenCommands(t.publicURL, serverID, name)
	guide := cliGuide + sdkGuide
	if t.collectorURL == "" {
		guide += " This Sancho does not know its collector's public address: ask the person for SANCHO_ENDPOINT."
	}
	out["next_steps"] = guide
	if t.publicURL != "" {
		out["dashboard_url"] = t.publicURL + "/#/servers/" + serverID + "/overview"
	}
	return out
}

func (t *tools) tokenResult(out map[string]any, serverID string, tok *monitorv1.IngestToken, secret string) map[string]any {
	env := map[string]string{"SANCHO_TOKEN": secret}
	if t.collectorURL != "" {
		env["SANCHO_ENDPOINT"] = t.collectorURL
	}
	out["env"] = env
	out["token"] = map[string]any{"id": tok.GetId(), "name": tok.GetName(), "prefix": tok.GetDisplayPrefix()}
	guide := connectGuide + sdkGuide
	if t.collectorURL == "" {
		guide += " This Sancho does not know its collector's public address: ask the person for SANCHO_ENDPOINT."
	}
	out["next_steps"] = guide
	if t.publicURL != "" {
		out["dashboard_url"] = t.publicURL + "/#/servers/" + serverID + "/overview"
	}
	return out
}
