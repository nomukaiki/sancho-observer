package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/nomukaiki/sancho-observer/pkg/mcp"
	"github.com/nomukaiki/sancho-observer/pkg/mcptools"
)

// toolCommand is a command that runs one of the Sancho MCP server's tools. Its flags are
// generated from the tool's input schema, so the CLI always offers what the tool accepts.
type toolCommand struct {
	name, tool string
	// positional names the schema properties filled by positional arguments, in order.
	positional []string
	// columns lists the table columns to show first.
	columns []string
	// summary overrides the tool's title.
	summary string
}

var toolCommands = []toolCommand{
	{name: "servers list", tool: "list_servers", columns: []string{"name", "id", "last_event", "url"}, summary: "List your MCP servers"},
	{name: "servers register", tool: "register_server", positional: []string{"name"}, summary: "Register an MCP server (then create its token with sancho tokens create)"},
	{name: "health", tool: "get_health_report", summary: "Is the server OK? Status, headline numbers and findings"},
	{name: "overview", tool: "get_overview", summary: "Requests, errors, latency, clients and tools for a time range"},
	{name: "errors", tool: "investigate_errors", summary: "Failed requests grouped into problems"},
	{name: "breakdown", tool: "get_breakdown", positional: []string{"dimension"}, summary: "Top values of a dimension (tool, client, status, ...) with stats"},
	{name: "compare", tool: "compare_periods", summary: "Compare a period with the one before it (did the release break anything?)"},
	{name: "usability", tool: "get_tool_usability", summary: "Which tools agents misunderstand (invalid params, retries, result size)"},
	{name: "transitions", tool: "get_tool_transitions", summary: "Which tool agents call after which"},
	{name: "sessions", tool: "get_session_outcomes", summary: "How agent sessions end: clean, struggling or abandoned"},
	{name: "feedback", tool: "get_feedback", summary: "How the server's users rated results"},
	{name: "agent-feedback", tool: "get_agent_feedback", summary: "What agents said about each tool (agent companion surveys)"},
	{name: "brief", tool: "get_improvement_brief", summary: "Improvement brief for the coding agent that maintains the server"},
	{name: "companion get", tool: "get_companion_config", summary: "Show the agent companion settings of a server"},
	{name: "companion set", tool: "update_companion_config", summary: "Change the agent companion settings (--config JSON, @file or - for stdin)"},
	{name: "experiments list", tool: "list_experiments", columns: []string{"title", "status", "outcome", "baseline_version", "candidate_version", "id"}, summary: "Improvement experiments of a server, newest first"},
	{name: "experiments plan", tool: "plan_experiment", summary: "Plan an improvement experiment (hypothesis, tools, metric, your own questions)"},
	{name: "experiments start", tool: "start_experiment", positional: []string{"experiment_id"}, summary: "Start a planned experiment (its survey campaign)"},
	{name: "experiments result", tool: "get_experiment_result", positional: []string{"experiment_id"}, summary: "Compare the versions before and after the change"},
	{name: "experiments conclude", tool: "conclude_experiment", positional: []string{"experiment_id"}, summary: "Conclude an experiment and record what was learned"},
	{name: "experiments library", tool: "get_survey_library", columns: []string{"category", "text", "type", "source"}, summary: "Survey questions to start from (starters and questions that improved servers)"},
	{name: "dashboards list", tool: "list_dashboards", columns: []string{"name", "id", "url"}, summary: "List dashboards"},
	{name: "dashboards get", tool: "get_dashboard", positional: []string{"dashboard_id"}, summary: "Show a dashboard and its widgets"},
	{name: "dashboards create", tool: "create_dashboard", positional: []string{"name"}, summary: "Create a dashboard"},
	{name: "dashboards delete", tool: "delete_dashboard", positional: []string{"dashboard_id"}, summary: "Delete a dashboard"},
	{name: "capabilities", tool: "get_client_capabilities", summary: "Which optional MCP features (elicitation, sampling, UI, ...) clients support"},
	{name: "events", tool: "list_events", columns: []string{"time", "tool", "status", "client", "duration_ms"}, summary: "Recent requests, newest first"},
	{name: "timeseries", tool: "get_timeseries", summary: "Metrics per time bucket"},
	{name: "catalog", tool: "get_catalog_usage", summary: "Tools, prompts and resources with their usage, including unused ones"},
}

// toolSchemas returns the tools' definitions (no connection needed).
func toolSchemas() map[string]mcp.Tool {
	out := map[string]mcp.Tool{}
	for _, t := range mcptools.Tools(mcptools.Options{}) {
		out[t.Name] = t
	}
	return out
}

func kebab(s string) string { return strings.ReplaceAll(s, "_", "-") }

// firstSentence shortens a schema description for --help ("e.g." does not end a sentence).
func firstSentence(s string) string {
	for from := 0; ; {
		i := strings.Index(s[from:], ". ")
		if i < 0 {
			return s
		}
		i += from
		if strings.HasSuffix(s[:i], "e.g") || strings.HasSuffix(s[:i], "i.e") || strings.HasSuffix(s[:i], "vs") {
			from = i + 2
			continue
		}
		return s[:i+1]
	}
}

func (tc toolCommand) command(schemas map[string]mcp.Tool) command {
	def := schemas[tc.tool]
	props, _ := def.InputSchema["properties"].(map[string]any)
	var required []string
	if r, ok := def.InputSchema["required"].([]string); ok {
		required = r
	}
	isRequired := func(p string) bool {
		for _, r := range required {
			if r == p {
				return true
			}
		}
		return false
	}
	args := map[string]any{}
	var argErr error
	summary := tc.summary
	if summary == "" {
		summary = def.Title
	}
	usage := ""
	for _, p := range tc.positional {
		if isRequired(p) {
			usage += " <" + kebab(p) + ">"
		} else {
			usage += " [" + kebab(p) + "]"
		}
	}
	return command{
		name: tc.name, summary: summary, usage: strings.TrimSpace(usage),
		help: def.Description + "\n\nSame as the Sancho MCP tool " + tc.tool + "; --json prints its structured result.",
		flags: func(fs *flag.FlagSet) {
			names := make([]string, 0, len(props))
			for p := range props {
				names = append(names, p)
			}
			sort.Strings(names)
			for _, p := range names {
				sch, _ := props[p].(map[string]any)
				desc, _ := sch["description"].(string)
				desc = firstSentence(desc)
				if isRequired(p) {
					desc += " (required)"
				}
				p := p
				set := func(v any) { args[p] = v }
				fail := func(err error) error {
					if argErr == nil {
						argErr = err
					}
					return err
				}
				flagName := kebab(p)
				if isGlobalFlag(flagName) || flagName == "server" {
					flagName = "server-" + flagName // e.g. register_server's url
				}
				switch {
				case p == "return_token":
					// Tokens go through sancho tokens create, which never prints them on a terminal.
				case p == "server_id":
					// --server is shared by every command (id or name); see call.resolveServer.
				case p == "filters":
					fs.Func("filter", "Filter as dimension=value, repeatable, e.g. --filter tool=search --filter status=tool_error", func(s string) error {
						k, v, ok := strings.Cut(s, "=")
						if !ok || k == "" {
							return fail(fmt.Errorf("--filter needs dimension=value, got %q", s))
						}
						f, _ := args["filters"].(map[string][]string)
						if f == nil {
							f = map[string][]string{}
						}
						f[k] = append(f[k], v)
						args["filters"] = f
						return nil
					})
				default:
					switch sch["type"] {
					case "string":
						if enum, ok := sch["enum"].([]string); ok {
							desc += " One of: " + strings.Join(enum, ", ") + "."
						}
						fs.Func(flagName, desc, func(s string) error { set(s); return nil })
					case "integer":
						fs.Func(flagName, desc, func(s string) error {
							n, err := strconv.Atoi(s)
							if err != nil {
								return fail(fmt.Errorf("--%s must be a whole number", flagName))
							}
							set(n)
							return nil
						})
					case "boolean":
						fs.BoolFunc(flagName, desc, func(s string) error {
							b, err := strconv.ParseBool(s)
							if err != nil {
								return fail(fmt.Errorf("--%s must be true or false", flagName))
							}
							set(b)
							return nil
						})
					case "array":
						if items, _ := sch["items"].(map[string]any); items["type"] == "string" {
							fs.Func(flagName, desc+" Repeatable or comma-separated.", func(s string) error {
								l, _ := args[p].([]string)
								for _, x := range strings.Split(s, ",") {
									if x = strings.TrimSpace(x); x != "" {
										l = append(l, x)
									}
								}
								set(l)
								return nil
							})
							continue
						}
						fallthrough
					default: // objects and lists of objects: JSON, @file or - (stdin)
						fs.Func(flagName, desc+" JSON, @file.json, or - to read stdin.", func(s string) error {
							v, err := readJSONArg(s)
							if err != nil {
								return fail(fmt.Errorf("--%s: %v", flagName, err))
							}
							set(v)
							return nil
						})
					}
				}
			}
		},
		server: props["server_id"] != nil,
		run: func(ctx context.Context, c *call) error {
			if argErr != nil {
				return usagef("%v", argErr)
			}
			if len(c.args) > len(tc.positional) {
				return usagef("too many arguments; run sancho %s --help", tc.name)
			}
			for i, a := range c.args {
				args[tc.positional[i]] = a
			}
			for _, r := range required {
				if _, ok := args[r]; !ok && r != "server_id" && !(tc.tool == "update_companion_config" && r == "revision") {
					return usagef("--%s is required; run sancho %s --help", kebab(r), tc.name)
				}
			}
			a, err := c.connect()
			if err != nil {
				return err
			}
			if _, ok := props["server_id"]; ok {
				id, err := c.resolveServer(ctx, a, isRequired("server_id") || tc.tool == "update_companion_config" || tc.tool == "get_companion_config")
				if err != nil {
					return err
				}
				if id != "" {
					args["server_id"] = id
				}
			}
			if tc.tool == "update_companion_config" {
				if _, ok := args["revision"]; !ok {
					// Without --revision, change the current settings.
					_, cur, err := a.callTool(ctx, "get_companion_config", map[string]any{"server_id": args["server_id"]})
					if err != nil {
						return err
					}
					if m, ok := cur.(map[string]any); ok {
						args["revision"] = m["revision"]
					}
				}
			}
			text, out, err := a.callTool(ctx, tc.tool, args)
			if err != nil {
				return err
			}
			if c.g.json {
				return c.printJSON(out)
			}
			if tc.tool == "register_server" {
				return c.printRegistered(out)
			}
			c.renderResult(text, out, tc.columns)
			return nil
		},
	}
}

func readJSONArg(s string) (any, error) {
	var raw []byte
	var err error
	switch {
	case s == "-":
		raw, err = io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	case strings.HasPrefix(s, "@"):
		raw, err = os.ReadFile(s[1:])
	default:
		raw = []byte(s)
	}
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("not valid JSON: %v", err)
	}
	return v, nil
}

func (c *call) printRegistered(out any) error {
	m, _ := out.(map[string]any)
	srv, _ := m["server"].(map[string]any)
	fmt.Fprintf(c.Stdout, "Registered %s (id %s).\n", cell(srv["name"]), cell(srv["id"]))
	if env, ok := m["env"].(map[string]any); ok {
		fmt.Fprintf(c.Stdout, "SANCHO_ENDPOINT for its environment: %s\n", cell(env["SANCHO_ENDPOINT"]))
	}
	fmt.Fprintf(c.Stdout, "\nCreate its ingest token straight into its secret store, for example:\n  sancho tokens create --server %s --name production --to gcp-secret:PROJECT/SECRET\n", cell(srv["id"]))
	return nil
}
