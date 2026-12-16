// Command tfc2s3 copies Terraform state out of HCP Terraform (Terraform
// Cloud) or Terraform Enterprise into an S3 bucket.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Kajabi/tfc2s3/internal/export"
	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
	"github.com/Kajabi/tfc2s3/internal/ui"
)

// version is set at build time with -ldflags "-X main.version=...". It has
// no initializer because the linker can only set a string that has none.
// Left alone, init fills it in.
var version string

func init() {
	if version == "" {
		version = "dev"
		if info, ok := debug.ReadBuildInfo(); ok {
			version = moduleVersion(info.Main.Version)
		}
	}
}

// pseudoVersion matches the timestamp and commit that Go puts in the
// version of a build from an untagged commit.
var pseudoVersion = regexp.MustCompile(`[-.]\d{14}-[0-9a-f]{12}`)

// moduleVersion turns the version Go recorded for the main module into
// the one to show. Only a release counts: a build from "go install
// ...@v1.2.3", or from a clean checkout of that tag. Anything else (an
// untagged commit, a modified tree, no information) is "dev".
func moduleVersion(v string) string {
	if v == "" || v == "(devel)" || strings.Contains(v, "+dirty") || pseudoVersion.MatchString(v) {
		return "dev"
	}
	return v
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := newApp(os.Stdin, os.Stdout, os.Stderr)
	os.Exit(a.run(ctx, os.Args[1:]))
}

// app carries the streams and the seams tests replace.
type app struct {
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	ui     *ui.UI
	prompt ui.Prompter
	// terminal is true when a person is at the keyboard.
	terminal bool
	// cmd is the command being run, for pointing at its help.
	cmd string
	// noColor records that --no-color was given, so that a command
	// printed for the user to run again carries it.
	noColor bool
	// nameWidth is the longest workspace name of the copy under way, so
	// that result lines form columns.
	nameWidth int

	whoAmI      func(context.Context, store.S3Options) (store.Identity, error)
	checkBucket func(context.Context, string, store.S3Options) (store.BucketInfo, error)
	openStore   func(context.Context, string, store.S3Options) (store.Store, error)
	profiles    func() []string
}

func newApp(stdin io.Reader, stdout, stderr io.Writer) *app {
	return &app{
		stdin:       stdin,
		stdout:      stdout,
		stderr:      stderr,
		ui:          ui.New(stderr),
		prompt:      ui.NewPrompter(stdin, stderr),
		terminal:    ui.IsTerminal(stdin) && ui.IsTerminal(stderr) && os.Getenv("CI") == "",
		whoAmI:      store.WhoAmI,
		checkBucket: store.CheckBucket,
		openStore:   store.Open,
		profiles:    store.Profiles,
	}
}

var (
	errUsage    = errors.New("usage error")
	errFailures = errors.New("some workspaces failed")
)

func usagef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, a...))
}

func (a *app) run(ctx context.Context, args []string) int {
	// --no-color applies to everything, so it is taken out before the
	// command sees its arguments.
	args = slices.DeleteFunc(slices.Clone(args), func(arg string) bool {
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name != "no-color" || !strings.HasPrefix(arg, "-") {
			return false
		}
		// "--no-color=false" is accepted and means what it says.
		if on, err := strconv.ParseBool(value); !hasValue || (err == nil && on) {
			a.ui.NoColor()
			a.noColor = true
		}
		return true
	})
	if len(args) > 0 {
		a.cmd = args[0]
	}
	var err error
	switch {
	case len(args) == 0 && a.terminal:
		a.cmd = "wizard"
		err = a.cmdWizard(ctx, nil)
	case len(args) == 0:
		printTopHelp(a.stderr)
		return 2
	case args[0] == "wizard":
		err = a.cmdWizard(ctx, args[1:])
	case args[0] == "list":
		err = a.cmdList(ctx, args[1:])
	case args[0] == "export":
		err = a.cmdExport(ctx, args[1:])
	case args[0] == "completion":
		err = a.cmdCompletion(args[1:])
	case args[0] == "__complete":
		a.cmdComplete(ctx, args[1:])
	case args[0] == "version", args[0] == "--version", args[0] == "-v":
		fmt.Fprintln(a.stdout, "tfc2s3", version)
	case args[0] == "help", args[0] == "-h", args[0] == "--help":
		printTopHelp(a.stdout)
	case strings.HasPrefix(args[0], "-"):
		// Flags with no command belong to the guided flow.
		a.cmd = "wizard"
		err = a.cmdWizard(ctx, args)
	default:
		names := make([]string, len(commands))
		for i, c := range commands {
			names[i] = c.name
		}
		msg := fmt.Sprintf("unknown command %q.", args[0])
		if s := closest(args[0], names); s != "" {
			msg += fmt.Sprintf(" Did you mean %s?", a.ui.Bold(s))
		}
		a.ui.Fail("%s", msg)
		a.ui.Hint("Run `tfc2s3 help` to see the commands.")
		return 2
	}
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, ui.ErrAborted), errors.Is(err, context.Canceled):
		a.ui.Blank()
		a.ui.Skip("Cancelled.")
		return 130
	case errors.Is(err, errFailures):
		return 1
	case errors.Is(err, errUsage):
		a.ui.Fail("%s", strings.TrimPrefix(err.Error(), errUsage.Error()+": "))
		if flagSet(a.cmd) != nil && a.cmd != "wizard" {
			a.ui.Hint("Run `tfc2s3 %s -h` to see its flags and examples.", a.cmd)
		}
		return 2
	default:
		a.ui.Fail("%v", err)
		return 1
	}
}

// list is a repeatable, comma-separated flag.
type list []string

func (l *list) String() string { return strings.Join(*l, ",") }
func (l *list) Set(v string) error {
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			*l = append(*l, s)
		}
	}
	return nil
}

// common holds the flags every command shares.
type common struct {
	org, hostname    string
	tags             list
	include, exclude list
	asJSON, noInput  bool
	// set records which flags were given on the command line.
	set map[string]bool
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.org, "org", os.Getenv("TF_CLOUD_ORGANIZATION"), "organization `name` (default: $TF_CLOUD_ORGANIZATION; asked for if missing)")
	host := os.Getenv("TF_CLOUD_HOSTNAME")
	if host == "" {
		host = tfc.DefaultHostname
	}
	fs.StringVar(&c.hostname, "hostname", host, "HCP Terraform or Terraform Enterprise `host` (default: $TF_CLOUD_HOSTNAME, else app.terraform.io)")
	fs.Var(&c.tags, "tag", "only workspaces that have this `tag`; several tags must all match")
	fs.Var(&c.include, "workspace", "only workspaces whose name matches this `glob`, such as 'network-*'")
	fs.Var(&c.exclude, "exclude", "skip workspaces whose name matches this `glob`")
	fs.BoolVar(&c.asJSON, "json", false, "print results as JSON")
	fs.BoolVar(&c.noInput, "no-input", false, "never ask questions; fail if something is missing")
	// Handled in run before the command's flags are parsed; registered so
	// that help and completion list it.
	fs.Bool("no-color", false, "turn color off (also: set NO_COLOR)")
}

func (a *app) parse(fs *flag.FlagSet, h help, c *common, args []string) error {
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printHelp(a.stdout, h, fs)
			return err
		}
		return usagef("%s", flagProblem(fs, err))
	}
	if fs.NArg() > 0 {
		return usagef("unexpected argument %q.", fs.Arg(0))
	}
	c.set = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { c.set[f.Name] = true })
	return nil
}

// host is the hostname as shown to people: without a scheme.
func (c *common) host() string {
	if i := strings.Index(c.hostname, "://"); i >= 0 {
		return c.hostname[i+3:]
	}
	return c.hostname
}

// canAsk reports whether it is acceptable to prompt.
func (a *app) canAsk(c *common) bool { return a.terminal && !c.noInput }

func notEmpty(what string) func(string) error {
	return func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New(what + " is required")
		}
		return nil
	}
}

// newClient returns a client that says so on screen whenever Terraform
// Cloud makes it wait, rather than look stuck.
func (a *app) newClient(hostname, token string) (*tfc.Client, error) {
	client, err := tfc.New(hostname, token, "tfc2s3/"+version)
	if err == nil {
		client.OnRetry = a.retryNotice(a.ui.Notice)
	}
	return client, err
}

func (a *app) retryNotice(show func(string, time.Duration)) func(time.Duration, string) {
	return func(wait time.Duration, reason string) {
		in := ui.Duration(wait)
		if wait >= time.Second {
			in = fmt.Sprintf("%ds", int(wait.Round(time.Second).Seconds()))
		}
		show(fmt.Sprintf("%s, retrying in %s", reason, in), wait)
	}
}

// connect returns a client whose token is known to work, asking for a
// token when there is none or the one found is rejected. verbose adds a
// line saying who is signed in.
func (a *app) connect(ctx context.Context, c *common, verbose bool) (*tfc.Client, error) {
	token, source, err := tfc.DiscoverToken(c.hostname)
	if err != nil {
		if !a.canAsk(c) {
			return nil, err
		}
		a.ui.Warn("No Terraform Cloud token found for %s.", a.ui.Bold(c.host()))
		return a.askToken(ctx, c)
	}
	client, err := a.newClient(c.hostname, token)
	if err != nil {
		return nil, err
	}
	var acct tfc.Account
	err = a.ui.Do("Checking your Terraform Cloud token…", func() (e error) {
		acct, e = client.Account(ctx)
		return e
	})
	switch {
	case tfc.IsUnauthorized(err):
		if !a.canAsk(c) {
			return nil, fmt.Errorf("%s rejected the token from %s; create a new one at %s", c.host(), source, tfc.TokenSettingsURL(c.hostname))
		}
		a.ui.Warn("%s rejected the token from %s. It may have expired.", a.ui.Bold(c.host()), source)
		return a.askToken(ctx, c)
	case err != nil && !errors.Is(err, tfc.ErrNotFound):
		return nil, fmt.Errorf("reaching %s: %w", c.host(), err)
	}
	if verbose {
		a.signedIn(c, acct, "token from "+source)
	}
	return client, nil
}

func (a *app) signedIn(c *common, acct tfc.Account, how string) {
	who := acct.Username
	if who == "" {
		who = "a team or organization token"
	}
	a.ui.OK("Signed in to %s as %s %s", c.host(), a.ui.Bold(who), a.ui.Dim("("+how+")"))
}

// loginCommand is the terraform command that saves a token for host.
// terraform login assumes app.terraform.io unless it is given a host.
func loginCommand(host string) string {
	if host == "" || host == tfc.DefaultHostname {
		return "terraform login"
	}
	return "terraform login " + host
}

// askToken prompts for a token until one works, then offers to save it.
func (a *app) askToken(ctx context.Context, c *common) (*tfc.Client, error) {
	a.ui.Hint("To create one:\n"+
		"  1. Open %s\n"+
		"     (in Terraform Cloud: your user icon → Account settings → Tokens)\n"+
		"  2. Choose \"Create an API token\", name it, and pick an expiration\n"+
		"  3. Copy the token it shows; it is shown only once\n"+
		"It needs read access to the workspaces you want to copy.\n"+
		"Or run `%s`, which saves one where tfc2s3 looks for it.",
		tfc.TokenSettingsURL(c.hostname), loginCommand(c.host()))
	for {
		token, err := a.prompt.Secret("Terraform Cloud API token", "Paste it here. Input is hidden.", notEmpty("A token"))
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(token)
		client, err := a.newClient(c.hostname, token)
		if err != nil {
			return nil, err
		}
		var acct tfc.Account
		err = a.ui.Do("Checking the token…", func() (e error) {
			acct, e = client.Account(ctx)
			return e
		})
		if tfc.IsUnauthorized(err) {
			a.ui.Fail("%s rejected that token. Check that you copied all of it and try again.", c.host())
			continue
		}
		if err != nil && !errors.Is(err, tfc.ErrNotFound) {
			return nil, fmt.Errorf("reaching %s: %w", c.host(), err)
		}
		a.signedIn(c, acct, "token you entered")

		path, _ := tfc.CredentialsFile()
		path = tilde(path)
		save, err := a.prompt.Confirm("Save this token for next time?",
			"Stores it in "+path+", the same place `terraform login` keeps it.", true)
		if err != nil {
			return nil, err
		}
		if save {
			if _, err := tfc.SaveToken(c.hostname, token); err != nil {
				a.ui.Warn("Could not save the token: %v", err)
			} else {
				a.ui.OK("Saved to %s", path)
				if env := tfc.TokenEnv(c.hostname); env != "" {
					a.ui.Hint("%s is set in your shell and takes precedence over the saved token. Unset it or update it.", env)
				}
			}
		} else {
			a.ui.Skip("Not saved. The token is used for this run only.")
		}
		return client, nil
	}
}

// chooseOrg fills in c.org, asking when the token can see several.
func (a *app) chooseOrg(ctx context.Context, c *common, client *tfc.Client) error {
	if c.org != "" {
		return nil
	}
	if !a.canAsk(c) {
		return usagef("--org is required (or set TF_CLOUD_ORGANIZATION)")
	}
	var orgs []string
	err := a.ui.Do("Looking up your organizations…", func() (e error) {
		orgs, e = client.ListOrganizations(ctx)
		return e
	})
	switch {
	case err != nil:
		return fmt.Errorf("listing organizations: %w", err)
	case len(orgs) == 0:
		return errors.New("this token cannot see any organization; use a user token, or pass --org")
	case len(orgs) == 1:
		c.org = orgs[0]
	default:
		opts := make([]ui.Option, len(orgs))
		for i, o := range orgs {
			opts[i] = ui.Option{Label: o, Value: o}
		}
		if c.org, err = a.prompt.Select("Which organization?", "", opts, orgs[0]); err != nil {
			return err
		}
	}
	a.ui.Answer("Organization", a.ui.Bold(c.org))
	return nil
}

// workspaces lists the organization's workspaces and applies the filters.
func (a *app) workspaces(ctx context.Context, c *common, client *tfc.Client) ([]tfc.Workspace, error) {
	var all []tfc.Workspace
	err := a.ui.Do("Loading workspaces from "+c.org+"…", func() (e error) {
		all, e = client.ListWorkspaces(ctx, c.org, c.tags)
		return e
	})
	if errors.Is(err, tfc.ErrNotFound) {
		return nil, fmt.Errorf("organization %q was not found, or this token cannot see it", c.org)
	}
	if err != nil {
		return nil, fmt.Errorf("listing workspaces of %s: %w", c.org, err)
	}
	selected, err := export.Select(all, c.include, c.exclude)
	if err != nil {
		return nil, usagef("%v", err)
	}
	return selected, nil
}

// ensureAWS makes sure opts select working AWS credentials, walking the
// user through signing in when they do not.
func (a *app) ensureAWS(ctx context.Context, c *common, opts *store.S3Options) (store.Identity, error) {
	check := func() (id store.Identity, err error) {
		err = a.ui.Do("Checking your AWS credentials…", func() (e error) {
			id, e = a.whoAmI(ctx, *opts)
			return e
		})
		return id, err
	}
	// unconfirmed handles credentials that exist but that STS would not
	// identify. They may still be allowed to write to the bucket, so this
	// is a warning, never a stop.
	unconfirmed := func(err error) (store.Identity, error) {
		a.ui.Warn("Could not confirm which AWS account these credentials belong to; continuing.")
		a.ui.Hint("%s", cause(err))
		return store.Identity{}, nil
	}
	id, err := check()
	switch {
	case err == nil:
		return id, nil
	case errors.Is(err, store.ErrIdentity):
		return unconfirmed(err)
	case !errors.Is(err, store.ErrNoCredentials):
		return id, err
	case !a.canAsk(c):
		return id, fmt.Errorf("%s\n    Sign in first (for example `aws sso login`), or pass --profile.\n    Cause: %s",
			awsProblem(err, opts.Profile), cause(err))
	}
	for {
		a.ui.Warn("%s", awsProblem(err, opts.Profile))
		choices := []ui.Option{}
		profiles := a.profiles()
		if len(profiles) > 0 {
			choices = append(choices, ui.Option{Label: "Use a profile from my AWS config", Value: "profile"})
		}
		choices = append(choices,
			ui.Option{Label: "Paste access keys (used for this run only, never saved)", Value: "keys"},
			ui.Option{Label: "Try again (I just signed in from another terminal)", Value: "retry"},
			ui.Option{Label: "Cancel", Value: "cancel"},
		)
		how, perr := a.prompt.Select("How should tfc2s3 sign in to AWS?", "", choices, choices[0].Value)
		if perr != nil {
			return id, perr
		}
		switch how {
		case "profile":
			popts := make([]ui.Option, len(profiles))
			for i, p := range profiles {
				popts[i] = ui.Option{Label: p, Value: p}
			}
			p, perr := a.prompt.Select("Which profile?", "Type / to filter.", popts, firstOr(opts.Profile, profiles[0]))
			if perr != nil {
				return id, perr
			}
			*opts = store.S3Options{SSE: opts.SSE, KMSKeyID: opts.KMSKeyID, Region: opts.Region, Profile: p}
		case "keys":
			key, perr := a.prompt.Input("AWS access key ID", "", "AKIA… or ASIA…", "", notEmpty("An access key ID"))
			if perr != nil {
				return id, perr
			}
			secret, perr := a.prompt.Secret("AWS secret access key", "Input is hidden.", notEmpty("A secret access key"))
			if perr != nil {
				return id, perr
			}
			session, perr := a.prompt.Secret("AWS session token", "Only for temporary credentials. Leave empty if you have none.", nil)
			if perr != nil {
				return id, perr
			}
			opts.Profile = ""
			opts.AccessKeyID, opts.SecretAccessKey, opts.SessionToken =
				strings.TrimSpace(key), strings.TrimSpace(secret), strings.TrimSpace(session)
		case "retry":
		default:
			a.ui.Hint("Sign in with one of these, then run tfc2s3 again:")
			a.ui.Code("aws sso login --profile <name>")
			a.ui.Code("export AWS_PROFILE=<name>")
			return id, ui.ErrAborted
		}
		id, err = check()
		switch {
		case err == nil:
			return id, nil
		case errors.Is(err, store.ErrIdentity):
			return unconfirmed(err)
		case !errors.Is(err, store.ErrNoCredentials):
			return id, err
		}
	}
}

// cause is the underlying error text, without the sentinel prefix and
// kept to one readable line.
func cause(err error) string {
	msg := err.Error()
	for _, sentinel := range []error{store.ErrNoCredentials, store.ErrIdentity} {
		msg = strings.TrimPrefix(msg, sentinel.Error()+": ")
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return msg
}

// awsProblem turns the SDK's error into one sentence a person can act on.
func awsProblem(err error, profile string) string {
	msg := strings.ToLower(err.Error())
	named := ""
	if profile != "" {
		named = " for profile " + profile
	}
	switch {
	case strings.Contains(msg, "sso") && (strings.Contains(msg, "expired") || strings.Contains(msg, "refresh") || strings.Contains(msg, "token")):
		login := "aws sso login"
		if profile != "" {
			login += " --profile " + profile
		}
		return "Your AWS SSO session" + named + " has expired. Run `" + login + "` to renew it."
	case strings.Contains(msg, "failed to get shared config profile"):
		return "AWS profile " + profile + " does not exist."
	}
	return "No usable AWS credentials found" + named + "."
}

// tilde shortens a path under the home directory for display.
func tilde(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(path, home+string(os.PathSeparator)) {
		return "~" + path[len(home):]
	}
	return path
}

func firstOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (a *app) cmdList(ctx context.Context, args []string) error {
	var c common
	fs := flag.NewFlagSet("tfc2s3 list", flag.ContinueOnError)
	c.register(fs)
	if err := a.parse(fs, listHelp, &c, args); err != nil {
		return err
	}
	client, err := a.connect(ctx, &c, false)
	if err != nil {
		return err
	}
	if err := a.chooseOrg(ctx, &c, client); err != nil {
		return err
	}
	wss, err := a.workspaces(ctx, &c, client)
	if err != nil {
		return err
	}
	if c.asJSON {
		if wss == nil {
			wss = []tfc.Workspace{}
		}
		return writeJSON(a.stdout, wss)
	}
	if len(wss) == 0 {
		a.ui.Info("No workspaces in %s match.", a.ui.Bold(c.org))
		return nil
	}
	rows := make([][]string, 0, len(wss))
	total, locked := 0, 0
	for _, w := range wss {
		total += w.ResourceCount
		if w.Locked {
			locked++
		}
		rows = append(rows, []string{
			w.Name, strconv.Itoa(w.ResourceCount), w.TerraformVersion, w.ExecutionMode, yesNo(w.Locked),
			dash(w.VCSRepo), dash(w.WorkingDirectory), dash(strings.Join(w.Tags, ",")),
		})
	}
	const lockedCol = 4
	ui.Table(a.stdout, []string{"WORKSPACE", "RESOURCES", "TERRAFORM", "MODE", "LOCKED", "VCS REPO", "DIRECTORY", "TAGS"}, rows, ui.TableOpts{
		Right:    map[int]bool{1: true},
		Warn:     func(col int, cell string) bool { return col == lockedCol && cell == "yes" },
		MaxWidth: ui.Width(a.stdout),
	})
	a.ui.Blank()
	footer := fmt.Sprintf("%s, %s in %s", a.ui.Bold(ui.Plural(len(wss), "workspace")), a.ui.Bold(ui.Plural(total, "resource")), c.org)
	if locked > 0 {
		footer += a.ui.Yellow(fmt.Sprintf("  ·  %d locked", locked))
	}
	a.ui.Info("%s", footer)
	return nil
}

// exportFlags are the options of export and of the guided flow.
type exportFlags struct {
	common
	dest string
	opts export.Options
	s3   store.S3Options
}

func (e *exportFlags) register(fs *flag.FlagSet) {
	e.common.register(fs)
	fs.StringVar(&e.dest, "to", "", "where the state goes: `DEST` (asked for if missing)")
	fs.StringVar(&e.opts.KeyTemplate, "key", export.DefaultKeyTemplate,
		"object key `template`; fields: .Workspace .Org .WorkspaceID .WorkingDirectory .Tags")
	fs.BoolVar(&e.opts.History, "history", false, "also copy every earlier state version, under <key>.history/")
	fs.BoolVar(&e.opts.Lock, "lock", false, "lock each workspace before reading it and leave it locked (use at cutover)")
	fs.BoolVar(&e.opts.DryRun, "dry-run", false, "show what would be copied without downloading or writing anything")
	fs.IntVar(&e.opts.Concurrency, "concurrency", 4, "how many workspaces to copy at once: `n`")
	fs.StringVar(&e.s3.Profile, "profile", "", "AWS `profile` to use (default: the AWS credential chain)")
	fs.StringVar(&e.s3.SSE, "sse", "", "S3 server-side encryption `mode`: AES256 or aws:kms (default: the bucket's setting)")
	fs.StringVar(&e.s3.KMSKeyID, "kms-key-id", "", "KMS `key` for --sse aws:kms (default: the bucket's key)")
	fs.StringVar(&e.s3.Region, "region", "", "AWS `region` of the bucket (default: detected)")
}

func (a *app) cmdExport(ctx context.Context, args []string) error {
	var e exportFlags
	fs := flag.NewFlagSet("tfc2s3 export", flag.ContinueOnError)
	e.register(fs)
	if err := a.parse(fs, exportHelp, &e.common, args); err != nil {
		return err
	}
	if e.opts.Concurrency < 1 {
		return usagef("--concurrency must be at least 1")
	}
	if e.dest == "" && !a.canAsk(&e.common) {
		return usagef("--to is required: s3://bucket[/prefix] or a local directory")
	}
	if e.dest != "" {
		if err := store.Validate(e.dest); err != nil {
			return usagef("%v", err)
		}
	}

	client, err := a.connect(ctx, &e.common, false)
	if err != nil {
		return err
	}
	if err := a.chooseOrg(ctx, &e.common, client); err != nil {
		return err
	}
	wss, err := a.workspaces(ctx, &e.common, client)
	if err != nil {
		return err
	}
	if len(wss) == 0 {
		return fmt.Errorf("no workspaces in %s match the filters", e.org)
	}
	e.opts.Org = e.org
	if _, err := export.Keys(e.opts.KeyTemplate, e.opts.Org, wss); err != nil {
		return usagef("%v", err)
	}
	if e.dest == "" {
		if e.dest, err = a.prompt.Input("Where should the state go?",
			"An S3 bucket (s3://bucket/prefix) or a local folder.", "s3://my-terraform-state", "", store.Validate); err != nil {
			return err
		}
		e.dest = strings.TrimSpace(e.dest)
	}
	if store.IsS3(e.dest) && !e.opts.DryRun {
		if _, err := a.ensureAWS(ctx, &e.common, &e.s3); err != nil {
			return err
		}
	}
	_, err = a.copy(ctx, client, &e, wss)
	return err
}

// copy runs the export and reports each workspace as it finishes.
func (a *app) copy(ctx context.Context, client *tfc.Client, e *exportFlags, wss []tfc.Workspace) ([]export.Result, error) {
	st, err := a.openStore(ctx, e.dest, e.s3)
	if err != nil {
		return nil, err
	}
	verb := "Copying"
	if e.opts.DryRun {
		verb = "Checking"
	}
	ex := &export.Exporter{TFC: client, Store: st, Opts: e.opts}
	a.nameWidth = 0
	for _, w := range wss {
		a.nameWidth = max(a.nameWidth, len(w.Name))
	}
	start := time.Now()
	var prog *ui.Progress
	if !e.asJSON {
		prog = a.ui.Progress(verb, len(wss))
		ex.Started = prog.Start
		ex.Progress = func(r export.Result) {
			lines := []string{a.resultLine(r)}
			if r.Note != "" {
				lines = append(lines, "    "+a.ui.Dim(r.Note))
			}
			prog.Finish(r.Workspace, r.Status == export.StatusFailed, lines...)
		}
		// Retry notices belong beside the progress bar while it is up.
		before := client.OnRetry
		client.OnRetry = a.retryNotice(prog.Note)
		defer func() { client.OnRetry = before }()
	}
	results, err := ex.Run(ctx, wss)
	if prog != nil {
		prog.Stop()
	}
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return results, ctx.Err()
	}
	elapsed := time.Since(start)

	counts := map[string]int{}
	bytes := 0
	var failed []export.Result
	for _, r := range results {
		counts[r.Status]++
		if r.Status == export.StatusExported {
			bytes += r.Bytes // a failed workspace may have downloaded, but copied nothing
		}
		if r.Status == export.StatusFailed {
			failed = append(failed, r)
		}
	}
	if e.asJSON {
		if err := writeJSON(a.stdout, results); err != nil {
			return results, err
		}
		if len(failed) > 0 {
			return results, errFailures
		}
		return results, nil
	}

	copied := fmt.Sprintf("%s copied", a.ui.Bold(strconv.Itoa(counts[export.StatusExported])))
	if e.opts.DryRun {
		copied = fmt.Sprintf("%s would be copied", a.ui.Bold(strconv.Itoa(counts[export.StatusDryRun])))
	} else if bytes > 0 {
		copied += " " + a.ui.Dim("("+ui.Bytes(bytes)+")")
	}
	parts := []string{copied}
	if n := counts[export.StatusNoState]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d without state", n))
	}
	if len(failed) > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", len(failed)))
	}
	a.ui.Blank()
	line := fmt.Sprintf("%s: %s%s", ui.Plural(len(results), "workspace"), strings.Join(parts, ", "), a.ui.Dim("  ·  "+ui.Duration(elapsed)))
	if len(failed) == 0 {
		a.ui.OK("%s", line)
		a.backendHint(e, st, results)
		return results, nil
	}
	a.ui.Fail("%s", line)

	// On a long run the failures have scrolled away: say them again.
	if len(results) > 10 {
		a.ui.Blank()
		rows := make([]ui.Pair, len(failed))
		for i, r := range failed {
			rows[i] = ui.Pair{Key: r.Workspace, Value: r.Error}
		}
		a.ui.Rows(a.ui.Mark("fail"), rows)
	}
	retry := *e
	retry.tags, retry.exclude, retry.include = nil, nil, nil
	for _, r := range failed {
		retry.include = append(retry.include, r.Workspace)
	}
	a.ui.Blank()
	a.ui.Info("To retry only %s:", map[bool]string{true: "that one", false: "those"}[len(failed) == 1])
	cmd := retry.command()
	if a.noColor {
		cmd += " --no-color"
	}
	a.ui.Code(cmd)
	return results, errFailures
}

// backendHint shows the backend "s3" block that reads one of the files
// just written, which is what the person needs next.
func (a *app) backendHint(e *exportFlags, st store.Store, results []export.Result) {
	if e.opts.DryRun || !store.IsS3(e.dest) {
		return
	}
	var r export.Result
	for _, r = range results {
		if r.Status == export.StatusExported {
			break
		}
	}
	// Not store.ParseS3: a location is a bucket and a raw object key, and
	// a key may hold characters ("?", "#", "%") that mean something in a URL.
	bucket, key, ok := strings.Cut(strings.TrimPrefix(r.Location, "s3://"), "/")
	if r.Status != export.StatusExported || !ok || !store.IsS3(r.Location) {
		return
	}
	region := `"<the bucket's region>"`
	if s, ok := st.(interface{ Region() string }); ok && s.Region() != "" {
		region = strconv.Quote(s.Region())
	}
	lock := "use_lockfile = true"
	if older(r.TerraformVersion, 1, 10) {
		lock = `dynamodb_table = "<your lock table>"  # use_lockfile needs Terraform 1.10+`
	}
	a.ui.Blank()
	if e.opts.Lock {
		a.ui.Info("Next, in each configuration, replace the cloud {} block. For %s:", a.ui.Bold(r.Workspace))
	} else {
		a.ui.Info("When you cut a workspace over, this replaces its cloud {} block. For %s:", a.ui.Bold(r.Workspace))
	}
	a.ui.Blank()
	a.ui.Block(fmt.Sprintf("terraform {\n  backend \"s3\" {\n    bucket = %q\n    key    = %q\n    region = %s\n    %s\n  }\n}", bucket, key, region, lock))
	a.ui.Blank()
	a.ui.Hint("Then run `terraform init -reconfigure` and `terraform plan`, and expect no changes.")
}

// older reports whether a Terraform version such as "1.7.5" is below
// major.minor. An unreadable version is not older.
func older(v string, major, minor int) bool {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return false
	}
	maj, err1 := strconv.Atoi(parts[0])
	mnr, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return maj < major || (maj == major && mnr < minor)
}

func (a *app) resultLine(r export.Result) string {
	name := a.ui.Bold(r.Workspace) + strings.Repeat(" ", max(0, a.nameWidth-len(r.Workspace)))
	switch r.Status {
	case export.StatusFailed:
		return fmt.Sprintf("  %s %s  %s", a.ui.Mark("fail"), name, r.Error)
	case export.StatusNoState:
		return fmt.Sprintf("  %s %s", a.ui.Mark("skip"), a.ui.Dim(strings.TrimRight(fmt.Sprintf("%-*s  no state yet", a.nameWidth, r.Workspace), " ")))
	case export.StatusDryRun:
		return fmt.Sprintf("  %s %s  %s", a.ui.Mark("ok"), name,
			a.ui.Dim(fmt.Sprintf("serial %d  → %s", r.Serial, r.Location)))
	}
	detail := fmt.Sprintf("serial %d · %s", r.Serial, ui.Bytes(r.Bytes))
	if r.HistoryVersions > 0 {
		detail += " · " + ui.Plural(r.HistoryVersions, "earlier version")
	}
	if r.Locked {
		detail += " · locked"
	}
	return fmt.Sprintf("  %s %s  %s", a.ui.Mark("ok"), name, a.ui.Dim(detail+"  → "+r.Location))
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
