package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Kajabi/tfc2s3/internal/tfc"
	"github.com/Kajabi/tfc2s3/internal/ui"
	"github.com/charmbracelet/lipgloss"
)

// example is one line of a help page's Examples section.
type example struct{ note, cmd string }

// group is a titled set of flags on a help page.
type group struct {
	title string
	flags []string
}

// help describes a command for its help page.
type help struct {
	summary  string
	usage    string
	examples []example
	groups   []group
	footer   string
}

const listFooter = "--tag, --workspace and --exclude can be repeated or given a comma-separated list."

var (
	selectionFlags = group{"Which workspaces", []string{"org", "tag", "workspace", "exclude", "hostname"}}
	outputFlags    = group{"Output", []string{"json", "no-input", "no-color"}}

	listHelp = help{
		summary: "List an organization's workspaces: size, Terraform version, lock state, tags.",
		usage:   "tfc2s3 list [flags]",
		examples: []example{
			{"Everything in an organization", "tfc2s3 list --org acme"},
			{"Only production, as JSON for a script", "tfc2s3 list --org acme --tag env:prod --json"},
		},
		groups: []group{selectionFlags, outputFlags},
		footer: listFooter,
	}
	exportHelp = help{
		summary: "Copy the current state of each workspace to S3 or a local directory.\nEvery file is checked against what Terraform Cloud reports before it is written.",
		usage:   "tfc2s3 export --to DEST [flags]",
		examples: []example{
			{"Rehearse: see what would be copied, write nothing", "tfc2s3 export --org acme --to s3://acme-terraform-state --dry-run"},
			{"Copy production workspaces", "tfc2s3 export --org acme --tag env:prod --to s3://acme-terraform-state"},
			{"Cut over: lock each workspace first, keep its full history", "tfc2s3 export --org acme --workspace 'network-*' --to s3://acme-terraform-state --lock --history"},
		},
		groups: []group{
			selectionFlags,
			{"Where it goes", []string{"to", "key", "profile", "region", "sse", "kms-key-id"}},
			{"How it runs", []string{"dry-run", "lock", "history", "concurrency"}},
			outputFlags,
		},
		footer: "DEST is s3://bucket[/prefix] or a local directory.\n" + listFooter,
	}
)

// wizardHelp is the guided flow's page: export's flags, each of which
// answers a question in advance.
func wizardHelp() help {
	h := exportHelp
	h.summary = "Walk through a copy step by step. Any flag given here answers its question in advance."
	h.usage = "tfc2s3 [flags]"
	h.examples = []example{
		{"Ask for everything", "tfc2s3"},
		{"Skip the questions already answered", "tfc2s3 wizard --org acme --to s3://acme-terraform-state"},
	}
	return h
}

const topHelp = `Copy Terraform state out of HCP Terraform (Terraform Cloud) or Terraform
Enterprise into an S3 bucket, one checked file at a time.

# Usage
  tfc2s3                     Guided walk-through: asks for whatever it needs
  tfc2s3 list [flags]        List an organization's workspaces
  tfc2s3 export [flags]      Copy state to S3 or a local directory
  tfc2s3 completion SHELL    Print a completion script for bash, zsh or fish
  tfc2s3 version

# Examples
  ~ Walk through a first copy
  tfc2s3
  ~ See what a copy of production would do
  tfc2s3 export --org acme --tag env:prod --to s3://acme-terraform-state --dry-run

# Credentials
  HCP Terraform   TFE_TOKEN, TF_TOKEN_<hostname>, or the "terraform login" file
  AWS             AWS_PROFILE, SSO, environment variables, instance or task role

  In a terminal tfc2s3 asks for anything that is missing. With --no-input, or
  in a script or CI, it never asks and fails saying what to set.

Run "tfc2s3 <command> -h" for a command's flags.
`

// helpStyles are the few styles a help page uses, plain when w is not a
// terminal.
type helpStyles struct{ head, dim, accent lipgloss.Style }

func newHelpStyles(w io.Writer) helpStyles {
	r := ui.Renderer(w)
	return helpStyles{
		head:   r.NewStyle().Bold(true),
		dim:    r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#6C6F7E", Dark: "#8B8FA3"}),
		accent: r.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "#6B3FD4", Dark: "#A98BFF"}),
	}
}

// printTopHelp writes the top-level help. In the text above, "# " opens a
// section and "~ " is a comment line of an example.
func printTopHelp(w io.Writer) {
	st := newHelpStyles(w)
	for _, line := range strings.Split(strings.TrimRight(topHelp, "\n"), "\n") {
		switch trimmed := strings.TrimSpace(line); {
		case strings.HasPrefix(line, "# "):
			line = st.head.Render(line[2:])
		case strings.HasPrefix(trimmed, "~ "):
			line = "  " + st.dim.Render("# "+trimmed[2:])
		}
		fmt.Fprintln(w, line)
	}
}

// printHelp writes a command's help page: what it does, examples, then
// its flags in groups.
func printHelp(w io.Writer, h help, fs *flag.FlagSet) {
	st := newHelpStyles(w)
	fmt.Fprintln(w, h.summary)
	fmt.Fprintf(w, "\n%s\n  %s\n", st.head.Render("Usage"), h.usage)
	fmt.Fprintf(w, "\n%s\n", st.head.Render("Examples"))
	for _, ex := range h.examples {
		fmt.Fprintf(w, "  %s\n  %s\n", st.dim.Render("# "+ex.note), ex.cmd)
	}

	type row struct{ left, desc string }
	var sections [][]row
	width := 0
	for _, g := range h.groups {
		var rows []row
		for _, name := range g.flags {
			f := fs.Lookup(name)
			if f == nil {
				continue
			}
			arg, desc := flag.UnquoteUsage(f)
			left := "--" + f.Name
			if arg != "" {
				left += " " + arg
			}
			if d := f.DefValue; d != "" && d != "false" && d != "0" && !strings.Contains(desc, "(default") {
				desc += fmt.Sprintf(" (default %s)", d)
			}
			rows = append(rows, row{left, desc})
			width = max(width, len(left))
		}
		sections = append(sections, rows)
	}
	wrapAt := 100
	if cols := ui.Width(w); cols > 0 && cols < wrapAt {
		wrapAt = cols
	}
	indent := 2 + width + 3
	for i, g := range h.groups {
		fmt.Fprintf(w, "\n%s\n", st.head.Render(g.title))
		for _, r := range sections[i] {
			lines := wrap(r.desc, max(30, wrapAt-indent))
			fmt.Fprintf(w, "  %s%s   %s\n", st.accent.Render(r.left), strings.Repeat(" ", width-len(r.left)), lines[0])
			for _, l := range lines[1:] {
				fmt.Fprintf(w, "%s%s\n", strings.Repeat(" ", indent), l)
			}
		}
	}
	fmt.Fprintln(w)
	for _, line := range strings.Split(h.footer, "\n") {
		fmt.Fprintln(w, st.dim.Render(line))
	}
}

// wrap breaks text into lines of at most width cells, at spaces.
func wrap(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(line)+1+len(word) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	return append(lines, line)
}

var (
	undefinedFlag = regexp.MustCompile(`^flag provided but not defined: -+(.+)$`)
	needsArgument = regexp.MustCompile(`^flag needs an argument: -+(.+)$`)
	singleDash    = regexp.MustCompile(`flag -(\w)`)
)

// flagProblem rewrites the flag package's parse error for people: flags
// with two dashes, and a suggestion for a mistyped name.
func flagProblem(fs *flag.FlagSet, err error) string {
	msg := err.Error()
	if m := undefinedFlag.FindStringSubmatch(msg); m != nil {
		var names []string
		fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
		out := fmt.Sprintf("unknown flag --%s.", m[1])
		if s := closest(m[1], names); s != "" {
			out += fmt.Sprintf(" Did you mean --%s?", s)
		}
		return out
	}
	if m := needsArgument.FindStringSubmatch(msg); m != nil {
		return fmt.Sprintf("--%s needs a value.", m[1])
	}
	return singleDash.ReplaceAllString(msg, "flag --$1")
}

// closest returns the candidate nearest to word, or "" when none is near
// enough to be what was meant.
func closest(word string, candidates []string) string {
	best, bestDist := "", max(2, len(word)/3)+1
	for _, c := range candidates {
		if d := distance(word, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	return best
}

// distance is the Damerau-Levenshtein edit distance (optimal string
// alignment), so that swapped neighbours count as one mistake.
func distance(a, b string) int {
	d := make([][]int, len(a)+1)
	for i := range d {
		d[i] = make([]int, len(b)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(a)][len(b)]
}

// commands are the names a person may type, for suggestions and
// completion.
var commands = []struct{ name, summary string }{
	{"list", "List an organization's workspaces"},
	{"export", "Copy state to S3 or a local directory"},
	{"completion", "Print a shell completion script"},
	{"help", "Show help"},
	{"version", "Show the version"},
}

const completionHelp = `Print a completion script for your shell. It completes commands, flags,
and (using your saved Terraform Cloud token) workspace names, tags and
organizations.

  bash   echo 'source <(tfc2s3 completion bash)' >> ~/.bashrc
  zsh    echo 'source <(tfc2s3 completion zsh)' >> ~/.zshrc
  fish   tfc2s3 completion fish > ~/.config/fish/completions/tfc2s3.fish
`

// Each script hands the words typed so far to "tfc2s3 __complete", which
// prints one candidate per line, optionally followed by a tab and a
// description. No candidates means: complete file names.
const (
	bashCompletion = `# tfc2s3 completion for bash
_tfc2s3() {
    # Bash splits COMP_WORDS at ":" and "=", which would break tags such
    # as env:prod and the --flag=value form, so the words are taken from
    # the line itself, split at whitespace only.
    local line="${COMP_LINE:0:$COMP_POINT}" cur skip reply
    local -a words
    read -ra words <<< "$line"
    [[ -z $line || $line == *[[:space:]] ]] && words+=("")
    cur="${words[${#words[@]}-1]}"
    # Bash replaces only what follows the last ":" or "=", so that much
    # of each candidate has to be dropped again.
    skip=""
    [[ $COMP_WORDBREAKS == *:* && $cur == *:* ]] && skip="${cur%"${cur##*:}"}"
    if [[ $COMP_WORDBREAKS == *=* && ${cur#"$skip"} == *=* ]]; then
        skip="${cur%"${cur##*=}"}"
    fi
    COMPREPLY=()
    while IFS= read -r reply; do
        reply="${reply%%$'\t'*}"
        [[ -n $reply ]] && COMPREPLY+=("${reply#"$skip"}")
    done < <(tfc2s3 __complete "${words[@]:1}" 2>/dev/null)
}
complete -o default -F _tfc2s3 tfc2s3
`
	zshCompletion = `#compdef tfc2s3
# tfc2s3 completion for zsh
_tfc2s3() {
    local -a values shown
    local line
    while IFS= read -r line; do
        [[ -z $line ]] && continue
        values+=("${line%%$'\t'*}")
        if [[ $line == *$'\t'* ]]; then
            shown+=("${line%%$'\t'*}  -- ${line#*$'\t'}")
        else
            shown+=("$line")
        fi
    done < <(tfc2s3 __complete "${(@)words[2,CURRENT]}" 2>/dev/null)
    if (( ${#values} )); then
        compadd -l -d shown -a values
    else
        _files
    fi
}
compdef _tfc2s3 tfc2s3
`
	fishCompletion = `# tfc2s3 completion for fish
complete -c tfc2s3 -f -a '(tfc2s3 __complete (commandline -opc)[2..-1] (commandline -ct) 2>/dev/null)'
complete -c tfc2s3 -l to -r -F
`
)

func (a *app) cmdCompletion(args []string) error {
	if len(args) == 1 {
		switch args[0] {
		case "bash":
			fmt.Fprint(a.stdout, bashCompletion)
			return nil
		case "zsh":
			fmt.Fprint(a.stdout, zshCompletion)
			return nil
		case "fish":
			fmt.Fprint(a.stdout, fishCompletion)
			return nil
		case "-h", "--help", "help":
			fmt.Fprint(a.stdout, completionHelp)
			return nil
		}
	}
	if len(args) == 0 {
		return usagef("completion needs a shell: bash, zsh or fish.")
	}
	return usagef("unknown shell %q. Use bash, zsh or fish.", args[0])
}

// flagSet returns the flags of a command, or nil if it has none.
func flagSet(cmd string) *flag.FlagSet {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	switch cmd {
	case "list":
		new(common).register(fs)
	case "export", "wizard":
		new(exportFlags).register(fs)
	default:
		return nil
	}
	return fs
}

// cmdComplete prints completion candidates for the words typed so far,
// the last of which is the one being completed. It never prompts and
// prints nothing when it cannot help.
func (a *app) cmdComplete(ctx context.Context, words []string) {
	if len(words) == 0 {
		words = []string{""}
	}
	cur := words[len(words)-1]
	var out []string
	add := func(value, desc string) {
		if strings.HasPrefix(value, cur) {
			if desc != "" {
				value += "\t" + desc
			}
			out = append(out, value)
		}
	}
	defer func() {
		for _, c := range out {
			fmt.Fprintln(a.stdout, c)
		}
	}()

	if len(words) == 1 {
		for _, c := range commands {
			add(c.name, c.summary)
		}
		return
	}
	if words[0] == "completion" {
		for _, sh := range []string{"bash", "zsh", "fish"} {
			add(sh, "")
		}
		return
	}
	fs := flagSet(words[0])
	if fs == nil {
		return
	}
	// The value of a flag, written either "--tag <cur>" or "--tag=<cur>".
	// In the second form the candidates carry the "--tag=" prefix, since
	// the shell replaces the whole word.
	name, prefix, isValue := "", "", false
	if n, v, ok := strings.Cut(cur, "="); ok && strings.HasPrefix(n, "-") {
		name, prefix, cur, isValue = strings.TrimLeft(n, "-"), n+"=", v, true
	} else if prev := words[len(words)-2]; strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") {
		name, isValue = strings.TrimLeft(prev, "-"), true
	}
	if f := fs.Lookup(name); isValue && f != nil && (!isBool(f) || prefix != "") {
		value := func(v string) {
			if strings.HasPrefix(v, cur) {
				out = append(out, prefix+v)
			}
		}
		switch name {
		case "sse":
			value("AES256")
			value("aws:kms")
		case "profile":
			for _, p := range a.profiles() {
				value(p)
			}
		case "org", "tag", "workspace", "exclude":
			for _, v := range a.remoteCandidates(ctx, name, words) {
				value(v)
			}
		}
		return
	}
	if strings.HasPrefix(cur, "-") {
		cur = "--" + strings.TrimLeft(cur, "-")
		fs.VisitAll(func(f *flag.Flag) {
			_, desc := flag.UnquoteUsage(f)
			if i := strings.IndexAny(desc, ";("); i > 0 {
				desc = strings.TrimSpace(desc[:i])
			}
			add("--"+f.Name, desc)
		})
	}
}

func isBool(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}

// flagValue finds the value given for a flag among words, in either the
// "--name value" or the "--name=value" form.
func flagValue(words []string, name string) string {
	for i, w := range words {
		w = strings.TrimLeft(w, "-")
		if w == name && i+1 < len(words)-1 {
			return words[i+1]
		}
		if strings.HasPrefix(w, name+"=") {
			return w[len(name)+1:]
		}
	}
	return ""
}

// remoteNames is what completion remembers about an organization.
type remoteNames struct {
	At         time.Time `json:"at"`
	Workspaces []string  `json:"workspaces"`
	Tags       []string  `json:"tags"`
}

// remoteCandidates asks Terraform Cloud for the values of a flag: the
// organizations the token can see, or an organization's workspace names
// or tags. Names are remembered for a few minutes so that pressing Tab
// stays quick. Any problem yields no candidates.
func (a *app) remoteCandidates(ctx context.Context, kind string, words []string) []string {
	host := firstOr(flagValue(words, "hostname"), firstOr(os.Getenv("TF_CLOUD_HOSTNAME"), tfc.DefaultHostname))
	token, _, err := tfc.DiscoverToken(host)
	if err != nil {
		return nil
	}
	client, err := tfc.New(host, token, "tfc2s3/"+version)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	if kind == "org" {
		orgs, _ := client.ListOrganizations(ctx)
		return orgs
	}
	org := firstOr(flagValue(words, "org"), os.Getenv("TF_CLOUD_ORGANIZATION"))
	if org == "" {
		return nil
	}
	names, ok := readCompletionCache(host, org)
	if !ok {
		wss, err := client.ListWorkspaces(ctx, org, nil)
		if err != nil {
			return nil
		}
		tags := map[string]bool{}
		for _, w := range wss {
			names.Workspaces = append(names.Workspaces, w.Name)
			for _, t := range w.Tags {
				tags[t] = true
			}
		}
		for t := range tags {
			names.Tags = append(names.Tags, t)
		}
		sort.Strings(names.Workspaces)
		sort.Strings(names.Tags)
		names.At = time.Now()
		writeCompletionCache(host, org, names)
	}
	if kind == "tag" {
		return names.Tags
	}
	return names.Workspaces
}

const completionCacheTTL = 5 * time.Minute

func completionCachePath(host, org string) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(host + "\x00" + org))
	return filepath.Join(dir, "tfc2s3", "complete-"+hex.EncodeToString(sum[:8])+".json"), nil
}

func readCompletionCache(host, org string) (remoteNames, bool) {
	var names remoteNames
	path, err := completionCachePath(host, org)
	if err != nil {
		return names, false
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &names) != nil || time.Since(names.At) > completionCacheTTL {
		return remoteNames{}, false
	}
	return names, true
}

func writeCompletionCache(host, org string, names remoteNames) {
	path, err := completionCachePath(host, org)
	if err != nil {
		return
	}
	data, err := json.Marshal(names)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o600)
}
