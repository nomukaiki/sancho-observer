package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitorv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/monitor/v1"
)

// parseDuration accepts Go durations plus days and weeks: "90d", "24h", "2w", "1h30m".
func parseDuration(s string) (time.Duration, error) {
	m := regexp.MustCompile(`^(\d+)([dw])$`).FindStringSubmatch(strings.TrimSpace(s))
	if m != nil {
		n, _ := strconv.Atoi(m[1])
		d := time.Duration(n) * 24 * time.Hour
		if m[2] == "w" {
			d *= 7
		}
		return d, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration; use for example 90d, 24h or 30m", s)
	}
	return d, nil
}

const pipeHelp = `The token is not printed on a terminal, so it does not end up in your scrollback or a screen share.
Send it straight to where it is needed instead:

  sancho tokens create ... | gcloud secrets versions add SECRET --data-file=- --project PROJECT
  sancho tokens create ... --to gcp-secret:PROJECT/SECRET
  sancho tokens create ... --to github-secret:OWNER/REPO/SANCHO_TOKEN
  sancho tokens create ... --to env-file:.env

or add --reveal to print it here anyway.`

type tokenFlags struct {
	name, expires, to string
	reveal            bool
}

func (t *tokenFlags) register(fs *flag.FlagSet, withName bool) {
	if withName {
		fs.StringVar(&t.name, "name", "", `Token label, e.g. "production (Cloud Run)" (required)`)
	}
	fs.StringVar(&t.expires, "expires", "", "Expire the token after this long (90d, 12h) or at an RFC 3339 time; default never")
	fs.StringVar(&t.to, "to", "", "Write the token to gcp-secret:<project>/<secret>, github-secret:<owner>/<repo>/<NAME> or env-file:<path>")
	fs.BoolVar(&t.reveal, "reveal", false, "Print the token even though stdout is a terminal")
}

func (t *tokenFlags) expireTime(now time.Time) (*timestamppb.Timestamp, error) {
	if t.expires == "" {
		return nil, nil
	}
	if at, err := time.Parse(time.RFC3339, t.expires); err == nil {
		return timestamppb.New(at), nil
	}
	d, err := parseDuration(t.expires)
	if err != nil || d <= 0 {
		return nil, usagef("--expires: use a duration such as 90d or an RFC 3339 time")
	}
	return timestamppb.New(now.Add(d)), nil
}

// output decides where a new token goes, before it is created: a destination (--to), stdout
// when it is not a terminal (a pipe) or --reveal, otherwise nowhere (an error that explains
// the options, so no token is created for nothing).
func (c *call) tokenOutput(ctx context.Context, t *tokenFlags) (destination, error) {
	if t.to != "" {
		if t.reveal {
			return nil, usagef("--reveal and --to don't go together: --to already stores the token")
		}
		d, err := parseDestination(t.to, c.Env)
		if err != nil {
			return nil, err
		}
		if err := d.prepare(ctx); err != nil {
			return nil, fmt.Errorf("%s: %w", d.describe(), err)
		}
		return d, nil
	}
	if c.g.json {
		return nil, usagef("--json prints the token's details, not the token: use it with --to")
	}
	if c.StdoutIsTerminal && !t.reveal {
		return nil, usagef("%s", pipeHelp)
	}
	return nil, nil
}

// deliver writes the secret to d, or to stdout followed by a newline when d is nil.
func (c *call) deliver(ctx context.Context, d destination, secret string) error {
	if d == nil {
		_, err := io.WriteString(c.rawStdout, secret+"\n")
		return err
	}
	return d.write(ctx, secret)
}

func tokensCreateCommand() command {
	t := &tokenFlags{}
	return command{
		name: "tokens create", summary: "Create an ingest token and send it straight to a secret store or a pipe",
		help: `Creates an ingest token for one MCP server. The token can only send usage data for that
server; it can't read analytics or change anything.

Where the token goes:
  - piped (stdout is not a terminal): only the token and a newline are printed, e.g.
      sancho tokens create --server 682cfa2f-... --name "production (Cloud Run)" \
        | gcloud secrets versions add my-sancho-token --data-file=- --project my-project
  - --to gcp-secret:<project>/<secret>: adds a Secret Manager version with Application
    Default Credentials (gcloud auth application-default login); the secret must exist.
  - --to github-secret:<owner>/<repo>/<NAME>: sets a GitHub Actions secret, with GH_TOKEN,
    GITHUB_TOKEN or the gh CLI's sign-in.
  - --to env-file:<path>: sets SANCHO_TOKEN in that file (created or updated, mode 0600).
  - on a terminal it is printed only with --reveal.`,
		server: true,
		flags:  func(fs *flag.FlagSet) { t.register(fs, true) },
		run: func(ctx context.Context, c *call) error {
			if len(c.args) > 0 {
				return usagef("tokens create takes no arguments; give the label with --name")
			}
			if strings.TrimSpace(t.name) == "" {
				return usagef(`--name is required, for example --name "production (Cloud Run)"`)
			}
			exp, err := t.expireTime(c.Now())
			if err != nil {
				return err
			}
			a, err := c.connect()
			if err != nil {
				return err
			}
			sid, err := c.resolveServer(ctx, a, true)
			if err != nil {
				return err
			}
			dest, err := c.tokenOutput(ctx, t)
			if err != nil {
				return err
			}
			tok, err := c.createAndDeliver(ctx, a, sid, t.name, exp, dest)
			if err != nil {
				return err
			}
			return c.reportCreated(tok, dest)
		},
	}
}

// createAndDeliver creates a token and hands it to dest; if that fails the new token is
// revoked again, so no unused secret stays valid.
func (c *call) createAndDeliver(ctx context.Context, a *api, serverID, name string, exp *timestamppb.Timestamp, dest destination) (*monitorv1.IngestToken, error) {
	res, err := a.servers.CreateToken(ctx, connect.NewRequest(&monitorv1.CreateTokenRequest{ServerId: serverID, Name: strings.TrimSpace(name), ExpireTime: exp}))
	if err != nil {
		return nil, err
	}
	tok, secret := res.Msg.GetToken(), res.Msg.GetTokenSecret()
	if err := c.deliver(ctx, dest, secret); err != nil {
		if _, rerr := a.servers.RevokeToken(ctx, connect.NewRequest(&monitorv1.RevokeTokenRequest{Id: tok.GetId()})); rerr != nil {
			c.warnf("could not revoke the unused token %s: %v. Revoke it with: sancho tokens revoke %s", tok.GetDisplayPrefix(), rerr, tok.GetDisplayPrefix())
		}
		where := "stdout"
		if dest != nil {
			where = dest.describe()
		}
		return nil, fmt.Errorf("writing the token to %s failed, so it was revoked again: %w", where, err)
	}
	return tok, nil
}

func (c *call) reportCreated(tok *monitorv1.IngestToken, dest destination) error {
	row := tokenRow(tok, "")
	if dest != nil {
		row["stored_in"] = dest.describe()
	}
	if c.g.json {
		return c.printJSON(row)
	}
	msg := fmt.Sprintf("Created ingest token %s (%q)", tok.GetDisplayPrefix(), tok.GetName())
	if tok.GetExpireTime() != nil {
		msg += ", expires " + tok.GetExpireTime().AsTime().Local().Format("2006-01-02 15:04")
	}
	if dest != nil {
		msg += ", stored in " + dest.describe()
	}
	c.infof("%s.", msg)
	return nil
}

// tokenRow is the documented JSON shape of a token in tokens list/create/rotate --json.
func tokenRow(t *monitorv1.IngestToken, serverName string) map[string]any {
	ts := func(p *timestamppb.Timestamp) any {
		if p == nil {
			return nil
		}
		return p.AsTime().UTC().Format(time.RFC3339)
	}
	row := map[string]any{
		"id": t.GetId(), "server_id": t.GetServerId(), "name": t.GetName(), "prefix": t.GetDisplayPrefix(),
		"created": ts(t.GetCreateTime()), "expires": ts(t.GetExpireTime()), "last_used": ts(t.GetLastUseTime()),
		"revoke_time": ts(t.GetRevokeTime()), "state": tokenState(t, time.Now()),
	}
	if serverName != "" {
		row["server"] = serverName
	}
	return row
}

// tokenState is active, revoking (revocation scheduled), expired or revoked.
func tokenState(t *monitorv1.IngestToken, now time.Time) string {
	switch {
	case t.GetRevokeTime() != nil && !t.GetRevokeTime().AsTime().After(now):
		return "revoked"
	case t.GetExpireTime() != nil && !t.GetExpireTime().AsTime().After(now):
		return "expired"
	case t.GetRevokeTime() != nil:
		return "revoking"
	}
	return "active"
}

// listTokens lists the tokens of one server, or of every server when serverID is "".
func (c *call) listTokens(ctx context.Context, a *api, serverID string) ([]*monitorv1.IngestToken, map[string]string, error) {
	names := map[string]string{}
	ids := []string{serverID}
	if serverID == "" {
		res, err := a.servers.ListServers(ctx, connect.NewRequest(&monitorv1.ListServersRequest{}))
		if err != nil {
			return nil, nil, err
		}
		ids = nil
		for _, s := range res.Msg.GetServers() {
			ids = append(ids, s.GetId())
			names[s.GetId()] = s.GetName()
		}
	}
	var out []*monitorv1.IngestToken
	for _, id := range ids {
		res, err := a.servers.ListTokens(ctx, connect.NewRequest(&monitorv1.ListTokensRequest{ServerId: id}))
		if err != nil {
			return nil, nil, err
		}
		out = append(out, res.Msg.GetTokens()...)
	}
	return out, names, nil
}

func tokensListCommand() command {
	var all bool
	return command{
		name: "tokens list", summary: "List ingest tokens: name, prefix, server, created, expires, last used (never the token)",
		server: true,
		flags:  func(fs *flag.FlagSet) { fs.BoolVar(&all, "all", false, "Include revoked and expired tokens") },
		run: func(ctx context.Context, c *call) error {
			a, err := c.connect()
			if err != nil {
				return err
			}
			sid, err := c.resolveServer(ctx, a, false)
			if err != nil {
				return err
			}
			if c.g.server == "" && c.Getenv("SANCHO_SERVER") == "" {
				sid = "" // the profile's default server does not narrow a listing
			}
			toks, names, err := c.listTokens(ctx, a, sid)
			if err != nil {
				return err
			}
			var rows []map[string]any
			for _, t := range toks {
				st := tokenState(t, c.Now())
				if !all && (st == "revoked" || st == "expired") {
					continue
				}
				rows = append(rows, tokenRow(t, names[t.GetServerId()]))
			}
			if c.g.json {
				if rows == nil {
					rows = []map[string]any{}
				}
				return c.printJSON(map[string]any{"tokens": rows})
			}
			cols := []string{"name", "prefix", "server", "created", "expires", "last_used", "state"}
			if sid != "" {
				cols = []string{"name", "prefix", "server_id", "created", "expires", "last_used", "state"}
			}
			c.printTable(rows, append(cols, ""))
			return nil
		},
	}
}

// findToken resolves a token by id or prefix (sancho_<public id>, with or without "_…").
func (c *call) findToken(ctx context.Context, a *api, ref string) (*monitorv1.IngestToken, error) {
	ref = strings.TrimSpace(ref)
	if strings.Count(ref, "_") >= 2 && strings.HasPrefix(ref, "sancho_") {
		// A full token was pasted: use only its public part and never echo the rest.
		parts := strings.SplitN(ref, "_", 3)
		ref = parts[0] + "_" + parts[1]
	}
	toks, _, err := c.listTokens(ctx, a, "")
	if err != nil {
		return nil, err
	}
	_, isID := uuid.Parse(ref)
	for _, t := range toks {
		if (isID == nil && t.GetId() == ref) || t.GetDisplayPrefix() == ref || strings.TrimPrefix(t.GetDisplayPrefix(), "sancho_") == ref {
			return t, nil
		}
	}
	return nil, usagef("no ingest token with id or prefix %q. sancho tokens list shows them", ref)
}

func tokensRevokeCommand() command {
	var in string
	return command{
		name: "tokens revoke", usage: "<prefix|id>", summary: "Revoke an ingest token now (or later with --in)",
		flags: func(fs *flag.FlagSet) {
			fs.StringVar(&in, "in", "", "Revoke after this long instead of now (e.g. 24h, at most 30d), so deployments can switch first")
		},
		run: func(ctx context.Context, c *call) error {
			if len(c.args) != 1 {
				return usagef("give the token's prefix (sancho_...) or id: sancho tokens revoke <prefix|id>")
			}
			a, err := c.connect()
			if err != nil {
				return err
			}
			tok, err := c.findToken(ctx, a, c.args[0])
			if err != nil {
				return err
			}
			req := &monitorv1.RevokeTokenRequest{Id: tok.GetId()}
			when := "now"
			if in != "" {
				d, err := parseDuration(in)
				if err != nil {
					return usagef("--in: %v", err)
				}
				at := c.Now().Add(d)
				req.RevokeTime = timestamppb.New(at)
				when = "at " + at.Local().Format("2006-01-02 15:04")
			}
			if _, err := a.servers.RevokeToken(ctx, connect.NewRequest(req)); err != nil {
				return err
			}
			if c.g.json {
				return c.printJSON(map[string]any{"id": tok.GetId(), "prefix": tok.GetDisplayPrefix(), "revoke_time": timeOrNow(req, c.Now())})
			}
			c.infof("Ingest token %s (%q) is revoked %s.", tok.GetDisplayPrefix(), tok.GetName(), when)
			return nil
		},
	}
}

func timeOrNow(req *monitorv1.RevokeTokenRequest, now time.Time) string {
	if req.RevokeTime != nil {
		return req.RevokeTime.AsTime().UTC().Format(time.RFC3339)
	}
	return now.UTC().Format(time.RFC3339)
}

func tokensRotateCommand() command {
	t := &tokenFlags{}
	var grace string
	return command{
		name: "tokens rotate", summary: "Replace a token: create a new one, store it, revoke the old one after a grace period",
		help: `Creates a new token with the same --name, writes it to --to (or a pipe), then revokes the
server's other active tokens with that name after --grace (default 24h), so running deployments
keep working until they pick up the new one. If writing the new token fails, nothing is revoked.`,
		server: true,
		flags: func(fs *flag.FlagSet) {
			t.register(fs, true)
			fs.StringVar(&grace, "grace", "24h", "How long old tokens keep working (0 revokes them now; at most 30d)")
		},
		run: func(ctx context.Context, c *call) error {
			if strings.TrimSpace(t.name) == "" {
				return usagef("--name is required: the label of the token to rotate (sancho tokens list shows them)")
			}
			g, err := parseDuration(grace)
			if grace == "0" {
				g, err = 0, nil
			}
			if err != nil || g < 0 || g > 30*24*time.Hour {
				return usagef("--grace must be a duration between 0 and 30d")
			}
			exp, err := t.expireTime(c.Now())
			if err != nil {
				return err
			}
			a, err := c.connect()
			if err != nil {
				return err
			}
			sid, err := c.resolveServer(ctx, a, true)
			if err != nil {
				return err
			}
			old, _, err := c.listTokens(ctx, a, sid)
			if err != nil {
				return err
			}
			var replace []*monitorv1.IngestToken
			for _, o := range old {
				if o.GetName() == strings.TrimSpace(t.name) && tokenState(o, c.Now()) == "active" {
					replace = append(replace, o)
				}
			}
			dest, err := c.tokenOutput(ctx, t)
			if err != nil {
				return err
			}
			tok, err := c.createAndDeliver(ctx, a, sid, t.name, exp, dest)
			if err != nil {
				return err
			}
			if err := c.reportCreated(tok, dest); err != nil {
				return err
			}
			at := c.Now().Add(g)
			var failed []string
			for _, o := range replace {
				req := &monitorv1.RevokeTokenRequest{Id: o.GetId()}
				if g > 0 {
					req.RevokeTime = timestamppb.New(at)
				}
				if _, err := a.servers.RevokeToken(ctx, connect.NewRequest(req)); err != nil {
					failed = append(failed, o.GetDisplayPrefix())
					c.warnf("could not revoke %s: %s", o.GetDisplayPrefix(), friendly(err))
					continue
				}
				if g > 0 {
					c.infof("Old token %s keeps working until %s.", o.GetDisplayPrefix(), at.Local().Format("2006-01-02 15:04"))
				} else {
					c.infof("Old token %s is revoked.", o.GetDisplayPrefix())
				}
			}
			if len(replace) == 0 {
				c.infof("There was no active token named %q to replace.", t.name)
			}
			if len(failed) > 0 {
				return errors.New("some old tokens were not revoked; revoke them with sancho tokens revoke " + strings.Join(failed, " "))
			}
			return nil
		},
	}
}

func serversUseCommand() command {
	return command{
		name: "servers use", usage: "<id|name>", summary: "Set the profile's default MCP server for --server",
		run: func(ctx context.Context, c *call) error {
			if len(c.args) != 1 {
				return usagef("give the server's id or name: sancho servers use <id|name>")
			}
			a, err := c.connect()
			if err != nil {
				return err
			}
			c.g.server = c.args[0]
			id, err := c.resolveServer(ctx, a, true)
			if err != nil {
				return err
			}
			p := a.cfg.Profiles[a.profileName]
			if p == nil {
				p = &Profile{URL: a.origin}
				a.cfg.Profiles[a.profileName] = p
			}
			p.Server = id
			if err := c.saveConfig(a.cfg); err != nil {
				return err
			}
			c.infof("Default server for profile %s: %s", a.profileName, id)
			return nil
		},
	}
}

func commands() []command {
	schemas := toolSchemas()
	out := []command{loginCommand(), logoutCommand(), whoamiCommand(), profilesCommand()}
	for _, tc := range toolCommands {
		out = append(out, tc.command(schemas))
		if tc.name == "servers register" {
			out = append(out, serversUseCommand())
		}
	}
	return append(out, tokensCreateCommand(), tokensListCommand(), tokensRevokeCommand(), tokensRotateCommand())
}
