// Package cli is the sancho command-line client (ADR 0021): sign-in with the deployment's
// accounts, the same analytics as the Sancho MCP server's tools, and ingest tokens that go
// straight into a secret store.
//
// The analytics commands run the MCP server's own tool handlers (package mcptools) against
// the monitor API over the network, so the CLI and the MCP server share one implementation;
// --json prints the tools' structured results.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/nomukaiki/sancho-observer/pkg/buildinfo"
)

// Version returns the CLI's version (set at build time, see pkg/buildinfo).
func Version() string { return buildinfo.Get().Version }

// Env is everything the CLI touches outside the process, so tests can replace it.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// StdoutIsTerminal decides whether tokens create may print the token (a pipe) or must not.
	StdoutIsTerminal bool
	Getenv           func(string) string
	// ConfigDir holds config.json (and credential files when there is no keychain).
	ConfigDir   string
	Keyring     Keyring
	OpenBrowser func(url string) error
	HTTP        *http.Client
	Now         func() time.Time
	After       func(time.Duration) <-chan time.Time
	// Run runs an external command and returns its stdout (gh auth token).
	Run func(ctx context.Context, name string, args ...string) (string, error)
	// GCPSecretManagerURL and GitHubAPIURL override the APIs used by --to (tests).
	GCPSecretManagerURL string
	GitHubAPIURL        string
	// GCPToken returns an OAuth token from Application Default Credentials. Nil: the real ADC.
	GCPToken func(ctx context.Context) (string, error)

	verbose bool
	// rawStdout is Stdout without redaction, used only by writeSecret.
	rawStdout io.Writer
}

// SystemEnv returns the Env of the real process.
func SystemEnv() *Env {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.TempDir(), "sancho-config")
	}
	if d := os.Getenv("SANCHO_CONFIG_DIR"); d != "" {
		dir = d
	} else {
		dir = filepath.Join(dir, "sancho")
	}
	return &Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		StdoutIsTerminal: isTerminal(os.Stdout),
		Getenv:           os.Getenv, ConfigDir: dir, Keyring: SystemKeyring{},
		OpenBrowser: openBrowser, HTTP: &http.Client{Timeout: 60 * time.Second},
		Now: time.Now, After: time.After,
		Run: func(ctx context.Context, name string, args ...string) (string, error) {
			out, err := exec.CommandContext(ctx, name, args...).Output()
			return string(out), err
		},
	}
}

func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func openBrowser(u string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", u).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	default:
		return exec.Command("xdg-open", u).Start()
	}
}

func (e *Env) infof(format string, args ...any) { fmt.Fprintf(e.Stderr, format+"\n", args...) }
func (e *Env) warnf(format string, args ...any) {
	fmt.Fprintf(e.Stderr, "Warning: "+format+"\n", args...)
}
func (e *Env) verbosef(format string, args ...any) {
	if e.verbose {
		fmt.Fprintf(e.Stderr, "[verbose] "+format+"\n", args...)
	}
}

// usageError is a mistake in the command line; the message says what to type instead.
type usageError struct{ msg string }

func (u *usageError) Error() string { return u.msg }

func usagef(format string, args ...any) error { return &usageError{fmt.Sprintf(format, args...)} }

// global holds the flags every command accepts.
type global struct {
	profile, url, server string
	json, verbose        bool
}

func (g *global) register(fs *flag.FlagSet) {
	fs.StringVar(&g.profile, "profile", "", "Profile (account) to use; default $SANCHO_PROFILE or the default profile")
	fs.StringVar(&g.url, "url", "", "Sancho web app origin, e.g. https://sancho.example.com (default: the profile's, or $SANCHO_URL)")
	fs.BoolVar(&g.json, "json", false, "Print machine-readable JSON (documented, stable)")
	fs.BoolVar(&g.verbose, "verbose", false, "Print requests to stderr (secrets masked)")
}

// command is one leaf command.
type command struct {
	name    string // "tokens create"
	summary string
	usage   string // arguments after the name
	help    string // longer text
	// flags registers the command's own flags; run gets the remaining positional args.
	flags func(fs *flag.FlagSet)
	// server adds --server (an MCP server id or name).
	server bool
	run    func(ctx context.Context, c *call) error
}

// call is one invocation of a command.
type call struct {
	*Env
	g    *global
	args []string
	fs   *flag.FlagSet
}

// Run runs the CLI with args (without the program name) and returns the exit code.
func Run(ctx context.Context, sys *Env, args []string) int {
	e := *sys
	env := &e
	env.rawStdout = env.Stdout
	env.Stdout = redactingWriter{env.Stdout}
	env.Stderr = redactingWriter{env.Stderr}
	err := run(ctx, env, args)
	if err == nil {
		return 0
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var ue *usageError
	if errors.As(err, &ue) {
		fmt.Fprintf(env.Stderr, "Error: %s\n", ue.msg)
		return 2
	}
	fmt.Fprintf(env.Stderr, "Error: %s\n", friendly(err))
	return 1
}

// friendly turns API errors into sentences with a next step.
func friendly(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		msg := ce.Message()
		switch ce.Code() {
		case connect.CodeUnauthenticated:
			return msg + ". Run: sancho login"
		case connect.CodePermissionDenied:
			if strings.Contains(msg, "insufficient_scope") {
				return msg + ". Run: sancho login"
			}
			return msg
		case connect.CodeNotFound:
			return msg + ". List what exists with: sancho servers list"
		case connect.CodeUnavailable:
			return "Sancho is unavailable (" + msg + "). Try again in a minute"
		}
		return msg
	}
	return err.Error()
}

func run(ctx context.Context, env *Env, args []string) error {
	cmds := commands()
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		if len(args) > 1 {
			return run(ctx, env, append(args[1:], "--help"))
		}
		printOverview(env.Stdout, cmds)
		return nil
	}
	if args[0] == "--version" || args[0] == "version" {
		fmt.Fprintf(env.Stdout, "sancho %s\n", Version())
		return nil
	}
	// Longest match of the command name: "tokens create", then "tokens".
	var cmd *command
	var rest []string
	for n := min(2, len(args)); n >= 1 && cmd == nil; n-- {
		name := strings.Join(args[:n], " ")
		for i := range cmds {
			if cmds[i].name == name {
				cmd, rest = &cmds[i], args[n:]
				break
			}
		}
	}
	if cmd == nil {
		// A group without a subcommand ("sancho tokens") shows the group's commands.
		var group []command
		for _, c := range cmds {
			if strings.HasPrefix(c.name, args[0]+" ") {
				group = append(group, c)
			}
		}
		if len(group) > 0 {
			fmt.Fprintf(env.Stdout, "Usage: sancho %s <command>\n\nCommands:\n", args[0])
			printCommands(env.Stdout, group)
			if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
				return usagef("unknown command %q; see the list above", strings.Join(args[:2], " "))
			}
			return nil
		}
		return usagef("unknown command %q. Run sancho --help for the list of commands", args[0])
	}
	g := &global{}
	fs := flag.NewFlagSet("sancho "+cmd.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	g.register(fs)
	if cmd.flags != nil {
		cmd.flags(fs)
	}
	if cmd.server {
		fs.StringVar(&g.server, "server", "", "MCP server id or name (default: $SANCHO_SERVER or the profile's, see sancho servers use)")
	}
	positional, err := parseInterspersed(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		printHelp(env.Stdout, cmd, fs)
		return flag.ErrHelp
	}
	if err != nil {
		return usagef("%v. Run sancho %s --help", err, cmd.name)
	}
	env.verbose = g.verbose
	return cmd.run(ctx, &call{Env: env, g: g, args: positional, fs: fs})
}

// parseInterspersed parses flags anywhere in args (Go's flag stops at the first positional).
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func printOverview(w io.Writer, cmds []command) {
	fmt.Fprint(w, `sancho: Sancho analytics for MCP servers, from your terminal.

Usage: sancho <command> [flags]

`)
	printCommands(w, cmds)
	fmt.Fprint(w, `
Flags for every command: --profile, --url, --json, --verbose. Run sancho <command> --help for details.
Docs: https://github.com/nomukaiki/sancho-observer/blob/main/docs/cli.md
`)
}

func printCommands(w io.Writer, cmds []command) {
	width := 0
	for _, c := range cmds {
		width = max(width, len(c.name))
	}
	for _, c := range cmds {
		fmt.Fprintf(w, "  %-*s  %s\n", width, c.name, c.summary)
	}
}

func printHelp(w io.Writer, cmd *command, fs *flag.FlagSet) {
	fmt.Fprintf(w, "Usage: sancho %s %s\n\n%s\n", cmd.name, strings.TrimSpace(cmd.usage+" [flags]"), cmd.summary)
	if cmd.help != "" {
		fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(cmd.help))
	}
	fmt.Fprintf(w, "\nFlags:\n")
	var names []string
	fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	sort.Slice(names, func(i, j int) bool {
		gi, gj := isGlobalFlag(names[i]), isGlobalFlag(names[j])
		if gi != gj {
			return !gi
		}
		return names[i] < names[j]
	})
	for _, n := range names {
		f := fs.Lookup(n)
		kind, _ := flag.UnquoteUsage(f)
		if kind != "" {
			kind = " " + kind
		}
		def := ""
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "0" && f.DefValue != "[]" {
			def = fmt.Sprintf(" (default %s)", f.DefValue)
		}
		fmt.Fprintf(w, "  --%s%s\n      %s%s\n", n, kind, f.Usage, def)
	}
}

func isGlobalFlag(n string) bool {
	return slices.Contains([]string{"profile", "url", "json", "verbose"}, n)
}
