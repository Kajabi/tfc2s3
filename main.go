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
	"strconv"
	"strings"
	"syscall"

	"github.com/Kajabi/tfc2s3/internal/export"
	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
	"github.com/Kajabi/tfc2s3/internal/ui"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `tfc2s3 copies Terraform state out of HCP Terraform (Terraform Cloud) or
Terraform Enterprise into an S3 bucket.

Usage:
  tfc2s3                                       Guided walk-through (asks what it needs)
  tfc2s3 list   [--org ORG] [filters]          Inventory workspaces
  tfc2s3 export [--org ORG] --to DEST [...]    Copy state to DEST
  tfc2s3 version

DEST is s3://bucket[/prefix] or a local directory.
Run "tfc2s3 <command> -h" for the options of a command.

In a terminal, tfc2s3 asks for anything it is missing: a Terraform Cloud
token, the organization, AWS credentials. Pass --no-input (or run it from a
script or CI) and it never asks; it fails with a message saying what to set.

Credentials are looked up in the usual places first:
  HCP Terraform  TFE_TOKEN, TF_TOKEN_<hostname>, or the "terraform login" credentials file
  AWS            AWS_PROFILE, SSO, environment variables, instance or task role
`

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
	var err error
	switch {
	case len(args) == 0 && a.terminal:
		err = a.cmdWizard(ctx, nil)
	case len(args) == 0:
		fmt.Fprint(a.stderr, usage)
		return 2
	case args[0] == "wizard":
		err = a.cmdWizard(ctx, args[1:])
	case args[0] == "list":
		err = a.cmdList(ctx, args[1:])
	case args[0] == "export":
		err = a.cmdExport(ctx, args[1:])
	case args[0] == "version", args[0] == "--version", args[0] == "-v":
		fmt.Fprintln(a.stdout, "tfc2s3", version)
	case args[0] == "help", args[0] == "-h", args[0] == "--help":
		fmt.Fprint(a.stdout, usage)
	default:
		a.ui.Fail("unknown command %q", args[0])
		fmt.Fprint(a.stderr, "\n"+usage)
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
	fs.StringVar(&c.org, "org", os.Getenv("TF_CLOUD_ORGANIZATION"), "organization `name` (default $TF_CLOUD_ORGANIZATION; asked for if missing)")
	host := os.Getenv("TF_CLOUD_HOSTNAME")
	if host == "" {
		host = tfc.DefaultHostname
	}
	fs.StringVar(&c.hostname, "hostname", host, "HCP Terraform or Terraform Enterprise `host`")
	fs.Var(&c.tags, "tag", "only workspaces with this `tag`; repeat or comma-separate to require several")
	fs.Var(&c.include, "workspace", "only workspaces whose name matches this `glob`; repeat or comma-separate for several")
	fs.Var(&c.exclude, "exclude", "skip workspaces whose name matches this `glob`; repeat or comma-separate for several")
	fs.BoolVar(&c.asJSON, "json", false, "print results as JSON")
	fs.BoolVar(&c.noInput, "no-input", false, "never ask questions; fail if something is missing")
}

func (a *app) parse(fs *flag.FlagSet, c *common, args []string) error {
	fs.SetOutput(a.stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		return usagef("unexpected argument %q", fs.Arg(0))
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
	client, err := tfc.New(c.hostname, token, "tfc2s3/"+version)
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

// askToken prompts for a token until one works, then offers to save it.
func (a *app) askToken(ctx context.Context, c *common) (*tfc.Client, error) {
	a.ui.Hint("Create one at %s\nUser settings → Tokens → Create an API token. It needs read access to your workspaces.",
		tfc.TokenSettingsURL(c.hostname))
	for {
		token, err := a.prompt.Secret("Terraform Cloud API token", "Paste it here. Input is hidden.", notEmpty("A token"))
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(token)
		client, err := tfc.New(c.hostname, token, "tfc2s3/"+version)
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
	if err := a.parse(fs, &c, args); err != nil {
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
	rows := make([][]string, 0, len(wss))
	total := 0
	for _, w := range wss {
		total += w.ResourceCount
		rows = append(rows, []string{
			w.Name, strconv.Itoa(w.ResourceCount), w.TerraformVersion, w.ExecutionMode, yesNo(w.Locked),
			dash(w.VCSRepo), dash(w.WorkingDirectory), dash(strings.Join(w.Tags, ",")),
		})
	}
	ui.Table(a.stdout, []string{"WORKSPACE", "RESOURCES", "TERRAFORM", "MODE", "LOCKED", "VCS REPO", "DIRECTORY", "TAGS"},
		rows, map[int]bool{1: true})
	a.ui.Blank()
	a.ui.Info("%s workspaces, %s resources in %s", a.ui.Bold(strconv.Itoa(len(wss))), a.ui.Bold(strconv.Itoa(total)), c.org)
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
	fs.StringVar(&e.dest, "to", "", "destination: s3://bucket[/prefix] or a local `directory` (asked for if missing)")
	fs.StringVar(&e.opts.KeyTemplate, "key", export.DefaultKeyTemplate,
		"object key `template`; fields: .Workspace .Org .WorkspaceID .WorkingDirectory .Tags")
	fs.BoolVar(&e.opts.History, "history", false, "also copy every earlier state version, under <key>.history/")
	fs.BoolVar(&e.opts.Lock, "lock", false, "lock each workspace before reading it and leave it locked (use at cutover)")
	fs.BoolVar(&e.opts.DryRun, "dry-run", false, "show what would be copied without downloading or writing anything")
	fs.IntVar(&e.opts.Concurrency, "concurrency", 4, "workspaces to copy at once (`n`)")
	fs.StringVar(&e.s3.Profile, "profile", "", "AWS `profile` to use (default: the AWS credential chain)")
	fs.StringVar(&e.s3.SSE, "sse", "", "S3 server-side encryption `mode`: AES256 or aws:kms (default: the bucket's setting)")
	fs.StringVar(&e.s3.KMSKeyID, "kms-key-id", "", "KMS `key` for --sse aws:kms (default: the bucket's key)")
	fs.StringVar(&e.s3.Region, "region", "", "AWS `region` of the bucket (default: detected)")
}

func (a *app) cmdExport(ctx context.Context, args []string) error {
	var e exportFlags
	fs := flag.NewFlagSet("tfc2s3 export", flag.ContinueOnError)
	e.register(fs)
	if err := a.parse(fs, &e.common, args); err != nil {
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
	var spin *ui.Spinner
	if !e.asJSON {
		done := 0
		spin = a.ui.Spin(fmt.Sprintf("%s 0/%d", verb, len(wss)))
		ex.Progress = func(r export.Result) {
			done++
			spin.Line(a.resultLine(r))
			if r.Note != "" {
				spin.Line("    " + a.ui.Dim(r.Note))
			}
			spin.Title(fmt.Sprintf("%s %d/%d", verb, done, len(wss)))
		}
	}
	results, err := ex.Run(ctx, wss)
	if spin != nil {
		spin.Stop()
	}
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return results, ctx.Err()
	}

	counts := map[string]int{}
	for _, r := range results {
		counts[r.Status]++
	}
	if e.asJSON {
		if err := writeJSON(a.stdout, results); err != nil {
			return results, err
		}
	} else {
		copied := "copied"
		if e.opts.DryRun {
			copied = "would be copied"
		}
		parts := []string{
			fmt.Sprintf("%s %s", a.ui.Bold(strconv.Itoa(counts[export.StatusExported]+counts[export.StatusDryRun])), copied),
			fmt.Sprintf("%d without state", counts[export.StatusNoState]),
			fmt.Sprintf("%d failed", counts[export.StatusFailed]),
		}
		a.ui.Blank()
		line := fmt.Sprintf("%d workspaces: %s", len(results), strings.Join(parts, ", "))
		if counts[export.StatusFailed] > 0 {
			a.ui.Fail("%s", line)
		} else {
			a.ui.OK("%s", line)
		}
	}
	if counts[export.StatusFailed] > 0 {
		return results, errFailures
	}
	return results, nil
}

func (a *app) resultLine(r export.Result) string {
	switch r.Status {
	case export.StatusFailed:
		return fmt.Sprintf("  %s %s  %s", a.ui.Mark("fail"), a.ui.Bold(r.Workspace), r.Error)
	case export.StatusNoState:
		return fmt.Sprintf("  %s %s", a.ui.Mark("skip"), a.ui.Dim(r.Workspace+"  no state yet"))
	case export.StatusDryRun:
		return fmt.Sprintf("  %s %s  %s", a.ui.Mark("ok"), a.ui.Bold(r.Workspace),
			a.ui.Dim(fmt.Sprintf("serial %d  → %s", r.Serial, r.Location)))
	}
	detail := fmt.Sprintf("serial %d · %s", r.Serial, ui.Bytes(r.Bytes))
	if r.HistoryVersions > 0 {
		detail += fmt.Sprintf(" · %d versions", r.HistoryVersions)
	}
	if r.Locked {
		detail += " · locked"
	}
	return fmt.Sprintf("  %s %s  %s", a.ui.Mark("ok"), a.ui.Bold(r.Workspace), a.ui.Dim(detail+"  → "+r.Location))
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
