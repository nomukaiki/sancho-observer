package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"sort"

	accountv1 "github.com/nomukaiki/sancho-observer/gen/go/sancho/account/v1"
)

func loginCommand() command {
	var device bool
	var provider string
	return command{
		name: "login", summary: "Sign in with your Google or GitHub account",
		help: `Opens your browser to sign in to Sancho, with the same account as the web app.
The browser comes back to this computer on 127.0.0.1 (a random port); --device instead prints
a link and a code to open on any device, for machines without a browser.

The sign-in is kept in your system keychain (or a file only you can read) and refreshed
automatically. Use --profile to keep several accounts, and sancho logout to sign out.`,
		flags: func(fs *flag.FlagSet) {
			fs.BoolVar(&device, "device", false, "Sign in with a code on another device (no browser on this machine)")
			fs.StringVar(&provider, "provider", "", "Sign-in provider to use directly: google or github")
		},
		run: func(ctx context.Context, c *call) error {
			if len(c.args) > 0 {
				return usagef("login takes no arguments")
			}
			if provider != "" && provider != "google" && provider != "github" {
				return usagef("--provider must be google or github")
			}
			cfg, err := c.loadConfig()
			if err != nil {
				return err
			}
			name, err := c.profileName(cfg)
			if err != nil {
				return err
			}
			p := cfg.Profiles[name]
			if p == nil {
				p = &Profile{}
			}
			origin, err := c.origin(p)
			if err != nil {
				return err
			}
			md, err := c.discover(ctx, origin)
			if err != nil {
				return err
			}
			var creds *Credentials
			if device {
				creds, err = c.loginDevice(ctx, origin, md, provider)
			} else {
				creds, err = c.loginBrowser(ctx, origin, md, provider)
			}
			if err != nil {
				return fmt.Errorf("sign-in failed: %w", err)
			}
			if old, _ := c.loadCredentials(name); old != nil && old.URL == origin {
				c.revokeQuietly(ctx, md, old)
			}
			if err := c.saveCredentials(name, creds); err != nil {
				return err
			}
			if p.URL != origin {
				p.Server = "" // a server id of another deployment means nothing here
			}
			p.URL = origin
			cfg.Profiles[name] = p
			if cfg.DefaultProfile == "" {
				cfg.DefaultProfile = name
			}
			if err := c.saveConfig(cfg); err != nil {
				return err
			}
			a, err := c.connect()
			if err != nil {
				return err
			}
			me, err := a.whoami(ctx)
			if err != nil {
				return err
			}
			p.Account, p.Provider = accountName(me), me.GetSignInProvider()
			if p.Provider == "" {
				p.Provider = provider
			}
			p.OrgID, p.OrgName = me.GetOrganization().GetId(), me.GetOrganization().GetName()
			if err := c.saveConfig(cfg); err != nil {
				return err
			}
			c.infof("Signed in to %s as %s, in organization %q (profile %s).", origin, p.Account, p.OrgName, name)
			return nil
		},
	}
}

func accountName(me *accountv1.GetCurrentUserResponse) string {
	if me.GetOperator() {
		return "operator (admin token)"
	}
	return me.GetUser().GetEmail()
}

// revokeQuietly revokes a refresh token (and with it the whole sign-in) on the server.
func (c *call) revokeQuietly(ctx context.Context, md *serverMetadata, creds *Credentials) error {
	if md.RevocationURL == "" {
		return errors.New("the server has no revocation endpoint")
	}
	err := c.postForm(ctx, md.RevocationURL, url.Values{"token": {creds.RefreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {clientID}}, nil)
	if err != nil {
		c.verbosef("revoke: %v", err)
	}
	return err
}

func logoutCommand() command {
	return command{
		name: "logout", summary: "Sign out: revoke this profile's sign-in on the server and forget it",
		run: func(ctx context.Context, c *call) error {
			cfg, err := c.loadConfig()
			if err != nil {
				return err
			}
			name, err := c.profileName(cfg)
			if err != nil {
				return err
			}
			creds, err := c.loadCredentials(name)
			if err != nil {
				return err
			}
			if creds == nil {
				c.infof("Profile %s is not signed in.", name)
				return nil
			}
			revoked := false
			if md, err := c.discover(ctx, creds.URL); err == nil {
				revoked = c.revokeQuietly(ctx, md, creds) == nil
			}
			c.deleteCredentials(name)
			if p := cfg.Profiles[name]; p != nil {
				p.Account, p.OrgID, p.OrgName, p.Provider = "", "", "", ""
				_ = c.saveConfig(cfg)
			}
			if !revoked {
				c.warnf("could not reach %s to revoke the sign-in; it was removed from this computer and expires on its own within 30 days.", creds.URL)
			}
			c.infof("Signed out (profile %s).", name)
			return nil
		},
	}
}

func whoamiCommand() command {
	return command{
		name: "whoami", summary: "Show the signed-in account, its sign-in provider and organization",
		run: func(ctx context.Context, c *call) error {
			a, err := c.connect()
			if err != nil {
				return err
			}
			me, err := a.whoami(ctx)
			if err != nil {
				return err
			}
			provider := me.GetSignInProvider()
			if provider == "" {
				provider = a.profile.Provider
			}
			out := map[string]any{
				"profile": a.profileName, "url": a.origin, "account": accountName(me), "provider": provider,
				"organization":   map[string]any{"id": me.GetOrganization().GetId(), "name": me.GetOrganization().GetName()},
				"role":           roleName(me.GetRole()),
				"default_server": a.profile.Server,
			}
			if c.Getenv("SANCHO_API_KEY") != "" {
				out["credentials"] = "SANCHO_API_KEY"
			}
			if c.g.json {
				return c.printJSON(out)
			}
			rows := [][2]string{{"Account", accountName(me)}, {"Signed in with", orDash(provider)},
				{"Organization", fmt.Sprintf("%s (%s)", me.GetOrganization().GetName(), me.GetOrganization().GetId())},
				{"Role", roleName(me.GetRole())}, {"Sancho", a.origin}, {"Profile", a.profileName}}
			if a.profile.Server != "" {
				rows = append(rows, [2]string{"Default server", a.profile.Server})
			}
			for _, r := range rows {
				fmt.Fprintf(c.Stdout, "%-15s %s\n", r[0]+":", r[1])
			}
			return nil
		},
	}
}

func roleName(r accountv1.Role) string {
	switch r {
	case accountv1.Role_ROLE_OWNER:
		return "owner"
	case accountv1.Role_ROLE_MEMBER:
		return "member"
	}
	return "-"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func profilesCommand() command {
	return command{
		name: "profiles", summary: "List profiles (accounts); pick one with --profile or SANCHO_PROFILE",
		run: func(ctx context.Context, c *call) error {
			cfg, err := c.loadConfig()
			if err != nil {
				return err
			}
			current, _ := c.profileName(cfg)
			var names []string
			for n := range cfg.Profiles {
				names = append(names, n)
			}
			sort.Strings(names)
			var rows []map[string]any
			for _, n := range names {
				p := cfg.Profiles[n]
				creds, _ := c.loadCredentials(n)
				rows = append(rows, map[string]any{"profile": n, "current": n == current, "url": p.URL, "account": p.Account,
					"organization": p.OrgName, "signed_in": creds != nil})
			}
			if c.g.json {
				return c.printJSON(map[string]any{"profiles": rows})
			}
			if len(rows) == 0 {
				c.infof("No profiles yet. Sign in with: sancho login --url https://<your Sancho>")
				return nil
			}
			c.printTable(rows, []string{"profile", "current", "account", "organization", "url", "signed_in"})
			return nil
		},
	}
}
