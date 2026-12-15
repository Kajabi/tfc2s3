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
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/Kajabi/tfc2s3/internal/export"
	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `tfc2s3 copies Terraform state out of HCP Terraform (Terraform Cloud) or
Terraform Enterprise into an S3 bucket.

Usage:
  tfc2s3 list   --org ORG [filters]            Inventory workspaces
  tfc2s3 export --org ORG --to DEST [options]  Copy state to DEST
  tfc2s3 version

DEST is s3://bucket[/prefix] or a local directory.
Run "tfc2s3 <command> -h" for the options of a command.

Authentication:
  HCP Terraform  TFE_TOKEN, TF_TOKEN_<hostname>, or the "terraform login" credentials file
  AWS            the standard AWS credential chain (AWS_PROFILE, SSO, instance role, ...)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "list":
		err = cmdList(ctx, args[1:], stdout, stderr)
	case "export":
		err = cmdExport(ctx, args[1:], stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintln(stdout, "tfc2s3", version)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "tfc2s3: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		fmt.Fprintln(stderr, "tfc2s3:", err)
		return 2
	case errors.Is(err, errFailures):
		return 1
	default:
		fmt.Fprintln(stderr, "tfc2s3:", err)
		return 1
	}
}

var (
	errUsage    = errors.New("usage error")
	errFailures = errors.New("some workspaces failed")
)

func usagef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errUsage, fmt.Sprintf(format, a...))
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
	asJSON           bool
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.org, "org", os.Getenv("TF_CLOUD_ORGANIZATION"), "organization `name` (default $TF_CLOUD_ORGANIZATION)")
	host := os.Getenv("TF_CLOUD_HOSTNAME")
	if host == "" {
		host = tfc.DefaultHostname
	}
	fs.StringVar(&c.hostname, "hostname", host, "HCP Terraform or Terraform Enterprise `host`")
	fs.Var(&c.tags, "tag", "only workspaces with this `tag`; repeat or comma-separate to require several")
	fs.Var(&c.include, "workspace", "only workspaces whose name matches this `glob`; repeat or comma-separate for several")
	fs.Var(&c.exclude, "exclude", "skip workspaces whose name matches this `glob`; repeat or comma-separate for several")
	fs.BoolVar(&c.asJSON, "json", false, "print results as JSON")
}

// workspaces returns the client and the workspaces the filters select.
func (c *common) workspaces(ctx context.Context) (*tfc.Client, []tfc.Workspace, error) {
	if c.org == "" {
		return nil, nil, usagef("--org is required (or set TF_CLOUD_ORGANIZATION)")
	}
	token, _, err := tfc.DiscoverToken(c.hostname)
	if err != nil {
		return nil, nil, err
	}
	client, err := tfc.New(c.hostname, token, "tfc2s3/"+version)
	if err != nil {
		return nil, nil, err
	}
	all, err := client.ListWorkspaces(ctx, c.org, c.tags)
	if err != nil {
		return nil, nil, fmt.Errorf("listing workspaces of %s: %w", c.org, err)
	}
	selected, err := export.Select(all, c.include, c.exclude)
	if err != nil {
		return nil, nil, usagef("%v", err)
	}
	return client, selected, nil
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("tfc2s3 "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		return usagef("unexpected argument %q", fs.Arg(0))
	}
	return nil
}

func cmdList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var c common
	fs := newFlagSet("list", stderr)
	c.register(fs)
	if err := parse(fs, args); err != nil {
		return err
	}
	_, wss, err := c.workspaces(ctx)
	if err != nil {
		return err
	}
	if c.asJSON {
		if wss == nil {
			wss = []tfc.Workspace{}
		}
		return writeJSON(stdout, wss)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "WORKSPACE\tRESOURCES\tTERRAFORM\tMODE\tLOCKED\tVCS REPO\tDIRECTORY\tTAGS")
	total := 0
	for _, w := range wss {
		total += w.ResourceCount
		fmt.Fprintf(tw, "%s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			w.Name, w.ResourceCount, w.TerraformVersion, w.ExecutionMode, yesNo(w.Locked),
			dash(w.VCSRepo), dash(w.WorkingDirectory), dash(strings.Join(w.Tags, ",")))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "\n%d workspaces, %d resources\n", len(wss), total)
	return nil
}

func cmdExport(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var (
		c      common
		dest   string
		opts   export.Options
		s3opts store.S3Options
	)
	fs := newFlagSet("export", stderr)
	c.register(fs)
	fs.StringVar(&dest, "to", "", "destination: s3://bucket[/prefix] or a local `directory`")
	fs.StringVar(&opts.KeyTemplate, "key", export.DefaultKeyTemplate,
		"object key `template`; fields: .Workspace .Org .WorkspaceID .WorkingDirectory .Tags")
	fs.BoolVar(&opts.History, "history", false, "also copy every earlier state version, under <key>.history/")
	fs.BoolVar(&opts.Lock, "lock", false, "lock each workspace before reading it and leave it locked (use at cutover)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "show what would be copied without downloading or writing anything")
	fs.IntVar(&opts.Concurrency, "concurrency", 4, "workspaces to copy at once (`n`)")
	fs.StringVar(&s3opts.SSE, "sse", "", "S3 server-side encryption `mode`: AES256 or aws:kms (default: the bucket's setting)")
	fs.StringVar(&s3opts.KMSKeyID, "kms-key-id", "", "KMS `key` for --sse aws:kms (default: the bucket's key)")
	fs.StringVar(&s3opts.Region, "region", "", "AWS `region` of the bucket (default: from AWS configuration)")
	if err := parse(fs, args); err != nil {
		return err
	}
	if dest == "" {
		return usagef("--to is required: s3://bucket[/prefix] or a local directory")
	}
	if opts.Concurrency < 1 {
		return usagef("--concurrency must be at least 1")
	}

	client, wss, err := c.workspaces(ctx)
	if err != nil {
		return err
	}
	if len(wss) == 0 {
		return fmt.Errorf("no workspaces in %s match the filters", c.org)
	}
	opts.Org = c.org
	if _, err := export.Keys(opts.KeyTemplate, opts.Org, wss); err != nil {
		return usagef("%v", err)
	}
	st, err := store.Open(ctx, dest, s3opts)
	if err != nil {
		return err
	}

	e := &export.Exporter{TFC: client, Store: st, Opts: opts}
	if !c.asJSON {
		e.Progress = func(r export.Result) {
			switch r.Status {
			case export.StatusFailed:
				fmt.Fprintf(stderr, "FAILED    %s: %s\n", r.Workspace, r.Error)
			case export.StatusNoState:
				fmt.Fprintf(stderr, "no state  %s\n", r.Workspace)
			case export.StatusDryRun:
				fmt.Fprintf(stderr, "would copy %s serial %d -> %s\n", r.Workspace, r.Serial, r.Location)
			default:
				fmt.Fprintf(stderr, "copied    %s serial %d -> %s\n", r.Workspace, r.Serial, r.Location)
			}
			if r.Note != "" {
				fmt.Fprintf(stderr, "          %s %s\n", r.Workspace, r.Note)
			}
		}
	}
	results, err := e.Run(ctx, wss)
	if err != nil {
		return err
	}

	counts := map[string]int{}
	for _, r := range results {
		counts[r.Status]++
	}
	if c.asJSON {
		if err := writeJSON(stdout, results); err != nil {
			return err
		}
	} else {
		fmt.Fprintf(stderr, "\n%d workspaces: %d %s, %d without state, %d failed\n",
			len(results), counts[export.StatusExported]+counts[export.StatusDryRun],
			map[bool]string{true: "would be copied", false: "copied"}[opts.DryRun],
			counts[export.StatusNoState], counts[export.StatusFailed])
	}
	if counts[export.StatusFailed] > 0 {
		return errFailures
	}
	return nil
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
