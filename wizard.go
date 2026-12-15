package main

import (
	"context"
	"flag"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/Kajabi/tfc2s3/internal/export"
	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
	"github.com/Kajabi/tfc2s3/internal/ui"
)

const wizardSteps = 5

// cmdWizard is the guided walk-through: it asks for whatever the flags
// did not already answer, shows what it is about to do, and does it.
func (a *app) cmdWizard(ctx context.Context, args []string) error {
	var e exportFlags
	fs := flag.NewFlagSet("tfc2s3 wizard", flag.ContinueOnError)
	e.register(fs)
	if err := a.parse(fs, wizardHelp(), &e.common, args); err != nil {
		return err
	}
	if !a.canAsk(&e.common) {
		return usagef("the guided walk-through needs a terminal; use `tfc2s3 export` in scripts")
	}
	if e.asJSON {
		return usagef("--json is for `tfc2s3 export`, not the guided walk-through")
	}

	a.ui.Banner(version)

	// 1. Terraform Cloud
	a.ui.Step(1, wizardSteps, "Terraform Cloud")
	client, err := a.connect(ctx, &e.common, true)
	if err != nil {
		return err
	}
	if e.set["org"] {
		a.ui.Answer("Organization", a.ui.Bold(e.org))
	}
	if err := a.chooseOrg(ctx, &e.common, client); err != nil {
		return err
	}
	e.opts.Org = e.org

	// 2. Workspaces
	a.ui.Step(2, wizardSteps, "Workspaces")
	wss, err := a.workspaces(ctx, &e.common, client)
	if err != nil {
		return err
	}
	if len(wss) == 0 {
		return fmt.Errorf("no workspaces in %s match the filters", e.org)
	}
	if wss, err = a.pickWorkspaces(&e, wss); err != nil {
		return err
	}

	// 3. Destination
	a.ui.Step(3, wizardSteps, "Destination")
	if err := a.pickDestination(ctx, &e); err != nil {
		return err
	}
	if err := a.pickKeys(&e, wss); err != nil {
		return err
	}

	// 4. Options
	a.ui.Step(4, wizardSteps, "Options")
	if err := a.pickOptions(&e); err != nil {
		return err
	}

	// 5. Review and copy
	a.ui.Step(5, wizardSteps, "Review")
	keys, err := export.Keys(e.opts.KeyTemplate, e.org, wss)
	if err != nil {
		return err
	}
	st, err := a.openStore(ctx, e.dest, e.s3)
	if err != nil {
		return err
	}
	a.ui.Summary("", []ui.Pair{
		{Key: "From", Value: fmt.Sprintf("%s on %s", a.ui.Bold(e.org), e.host())},
		{Key: "Workspaces", Value: fmt.Sprintf("%s  %s", a.ui.Bold(strconv.Itoa(len(wss))), a.ui.Dim(sample(wss)))},
		{Key: "To", Value: a.ui.Bold(e.dest)},
		{Key: "Example", Value: a.ui.Dim(st.Location(keys[wss[0].ID]))},
		{Key: "History", Value: map[bool]string{true: "every earlier version too", false: "current state only"}[e.opts.History]},
		{Key: "Terraform Cloud", Value: map[bool]string{
			true:  "each workspace is " + a.ui.Bold("locked") + " and stays locked",
			false: "left untouched (read-only)",
		}[e.opts.Lock]},
	})
	a.ui.Blank()

	action := "copy"
	if !e.set["dry-run"] {
		action, err = a.prompt.Select("Ready?", "", []ui.Option{
			{Label: fmt.Sprintf("Copy %d state files now", len(wss)), Value: "copy"},
			{Label: "Dry run first (reads only, writes nothing)", Value: "dry"},
			{Label: "Cancel", Value: "cancel"},
		}, "copy")
		if err != nil {
			return err
		}
	} else if e.opts.DryRun {
		action = "dry"
	}
	if action == "cancel" {
		return ui.ErrAborted
	}
	if action == "dry" {
		dry := e
		dry.opts.DryRun, dry.opts.Lock = true, false
		if _, err := a.copy(ctx, client, &dry, wss); err != nil {
			return err
		}
		if e.set["dry-run"] {
			return nil
		}
		ok, err := a.prompt.Confirm(fmt.Sprintf("Copy %d state files for real now?", len(wss)), "", true)
		if err != nil {
			return err
		}
		if !ok {
			return ui.ErrAborted
		}
	}

	e.opts.DryRun = false
	if action == "dry" {
		a.ui.Blank()
	}
	_, copyErr := a.copy(ctx, client, &e, wss)

	a.ui.Blank()
	if copyErr == nil {
		if e.opts.Lock {
			a.ui.Info("The workspaces are now locked in Terraform Cloud, so these copies are final.")
			if !store.IsS3(e.dest) {
				a.ui.Hint("Next, in each configuration: replace the cloud {} block with backend \"s3\",\nrun `terraform init -reconfigure`, then `terraform plan` and expect no changes.")
			}
		} else {
			a.ui.Info("That was a rehearsal: Terraform Cloud is unchanged and still the source of truth.")
			a.ui.Hint("When you cut over for real, run it again with --lock.")
		}
	}
	a.ui.Info("To repeat this without the questions:")
	a.ui.Code(e.command())
	a.ui.Blank()
	return copyErr
}

// sample names a few workspaces for the review box.
func sample(wss []tfc.Workspace) string {
	names := make([]string, 0, 3)
	for i, w := range wss {
		if i == 3 {
			break
		}
		names = append(names, w.Name)
	}
	s := strings.Join(names, ", ")
	if len(wss) > 3 {
		s += fmt.Sprintf(", and %d more", len(wss)-3)
	}
	return s
}

func (a *app) pickWorkspaces(e *exportFlags, wss []tfc.Workspace) ([]tfc.Workspace, error) {
	resources := 0
	for _, w := range wss {
		resources += w.ResourceCount
	}
	found := fmt.Sprintf("%s workspaces, %s resources", a.ui.Bold(strconv.Itoa(len(wss))), a.ui.Bold(strconv.Itoa(resources)))
	if e.set["tag"] || e.set["workspace"] || e.set["exclude"] {
		a.ui.Answer("Selected by your flags", found)
		return wss, nil
	}
	a.ui.OK("Found %s", found)
	if len(wss) == 1 {
		return wss, nil
	}

	tagCount := map[string]int{}
	for _, w := range wss {
		for _, t := range w.Tags {
			tagCount[t]++
		}
	}
	choices := []ui.Option{{Label: fmt.Sprintf("All %d workspaces", len(wss)), Value: "all"}}
	if len(tagCount) > 0 {
		choices = append(choices, ui.Option{Label: "Only those with a tag…", Value: "tag"})
	}
	choices = append(choices, ui.Option{Label: "Let me pick from the list…", Value: "pick"})
	which, err := a.prompt.Select("Which workspaces should be copied?", "", choices, "all")
	if err != nil {
		return nil, err
	}

	switch which {
	case "tag":
		tags := make([]string, 0, len(tagCount))
		for t := range tagCount {
			tags = append(tags, t)
		}
		sort.Slice(tags, func(i, j int) bool {
			if tagCount[tags[i]] != tagCount[tags[j]] {
				return tagCount[tags[i]] > tagCount[tags[j]]
			}
			return tags[i] < tags[j]
		})
		opts := make([]ui.Option, len(tags))
		for i, t := range tags {
			opts[i] = ui.Option{Label: fmt.Sprintf("%s  (%d)", t, tagCount[t]), Value: t}
		}
		tag, err := a.prompt.Select("Which tag?", "Type / to filter.", opts, tags[0])
		if err != nil {
			return nil, err
		}
		e.tags = list{tag}
		var kept []tfc.Workspace
		for _, w := range wss {
			for _, t := range w.Tags {
				if t == tag {
					kept = append(kept, w)
					break
				}
			}
		}
		wss = kept
	case "pick":
		opts := make([]ui.Option, len(wss))
		for i, w := range wss {
			opts[i] = ui.Option{Label: fmt.Sprintf("%s  (%d resources)", w.Name, w.ResourceCount), Value: w.Name}
		}
		names, err := a.prompt.MultiSelect("Pick workspaces", "Space selects, / filters, Enter confirms.", opts)
		if err != nil {
			return nil, err
		}
		e.include = list(names)
		if wss, err = export.Select(wss, names, nil); err != nil {
			return nil, err
		}
	}
	a.ui.Answer("Copying", fmt.Sprintf("%s workspaces  %s", a.ui.Bold(strconv.Itoa(len(wss))), a.ui.Dim(sample(wss))))
	return wss, nil
}

func (a *app) pickDestination(ctx context.Context, e *exportFlags) error {
	asked := false
	for {
		if e.dest == "" {
			dest, err := a.prompt.Input("Where should the state go?",
				"An S3 bucket (s3://bucket/prefix) or a local folder.", "s3://my-terraform-state", "", store.Validate)
			if err != nil {
				return err
			}
			e.dest, asked = strings.TrimSpace(dest), true
		} else if err := store.Validate(e.dest); err != nil {
			return usagef("%v", err)
		}

		if !store.IsS3(e.dest) {
			a.ui.Answer("Destination", a.ui.Bold(e.dest)+a.ui.Dim("  (local folder)"))
			a.ui.Hint("State files contain secrets. They are written readable by you only; delete them when you are done.")
			return nil
		}
		a.ui.Answer("Destination", a.ui.Bold(e.dest))

		id, err := a.ensureAWS(ctx, &e.common, &e.s3)
		if err != nil {
			return err
		}
		if id.Account != "" {
			a.ui.OK("AWS account %s  %s", a.ui.Bold(id.Account), a.ui.Dim(id.ARN))
		}

		var info store.BucketInfo
		err = a.ui.Do("Checking the bucket…", func() (e2 error) {
			info, e2 = a.checkBucket(ctx, e.dest, e.s3)
			return e2
		})
		retry := false
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			a.ui.Fail("%v", err)
			next, perr := a.prompt.Select("What would you like to do?", "", []ui.Option{
				{Label: "Enter a different destination", Value: "again"},
				{Label: "Use it anyway", Value: "use"},
				{Label: "Cancel", Value: "cancel"},
			}, "again")
			if perr != nil {
				return perr
			}
			if next == "cancel" {
				return ui.ErrAborted
			}
			retry = next == "again"
		case info.Versioning == "Enabled":
			a.ui.OK("Bucket is reachable in %s, versioning is on", info.Region)
		case info.Versioning == "unknown":
			a.ui.OK("Bucket is reachable in %s", info.Region)
			a.ui.Hint("Could not read its versioning setting. Make sure versioning is on.")
		default:
			a.ui.Warn("Versioning is %s on this bucket.", a.ui.Bold("off"))
			a.ui.Hint("Without it, each copy overwrites the last and a bad state write cannot be undone.")
			ok, perr := a.prompt.Confirm("Use this bucket anyway?", "", false)
			if perr != nil {
				return perr
			}
			retry = !ok
		}
		if !retry {
			return nil
		}
		if !asked && e.set["to"] {
			a.ui.Hint("Ignoring --to %s.", e.dest)
		}
		e.dest = ""
	}
}

func (a *app) pickKeys(e *exportFlags, wss []tfc.Workspace) error {
	if e.set["key"] {
		return nil
	}
	first := wss[0].Name
	layout, err := a.prompt.Select("How should the files be named?",
		"Pick the layout your new backend \"s3\" configuration will read.", []ui.Option{
			{Label: fmt.Sprintf("One folder per workspace   %s/terraform.tfstate", first), Value: "default"},
			{Label: "A custom template…", Value: "custom"},
		}, "default")
	if err != nil {
		return err
	}
	if layout == "custom" {
		tmpl, err := a.prompt.Input("Key template",
			"Fields: {{.Workspace}} {{.Org}} {{.WorkspaceID}} {{.WorkingDirectory}}. For Terraform CLI workspaces use env:/{{.Workspace}}/<name>/terraform.tfstate",
			export.DefaultKeyTemplate, export.DefaultKeyTemplate, func(s string) error {
				_, err := export.Keys(strings.TrimSpace(s), e.org, wss)
				return err
			})
		if err != nil {
			return err
		}
		e.opts.KeyTemplate = strings.TrimSpace(tmpl)
	}
	keys, err := export.Keys(e.opts.KeyTemplate, e.org, wss)
	if err != nil {
		return err
	}
	a.ui.Answer("Object keys", e.opts.KeyTemplate+a.ui.Dim("  e.g. "+keys[wss[0].ID]))
	return nil
}

func (a *app) pickOptions(e *exportFlags) error {
	var err error
	if !e.set["history"] {
		if e.opts.History, err = a.prompt.Confirm("Also copy every earlier state version?",
			"Keeps Terraform Cloud's full history next to each state. Slower, and usually not needed.", false); err != nil {
			return err
		}
	}
	a.ui.Answer("History", map[bool]string{true: "every earlier version too", false: "current state only"}[e.opts.History])

	if !e.set["lock"] {
		mode, err := a.prompt.Select("Is this a rehearsal or the real cutover?", "", []ui.Option{
			{Label: "Rehearsal: only read from Terraform Cloud, change nothing there", Value: "rehearsal"},
			{Label: "Cutover: lock each workspace first, so nothing changes after the copy", Value: "cutover"},
		}, "rehearsal")
		if err != nil {
			return err
		}
		e.opts.Lock = mode == "cutover"
	}
	a.ui.Answer("Mode", map[bool]string{true: "cutover, workspaces will be locked", false: "rehearsal, Terraform Cloud is left untouched"}[e.opts.Lock])
	return nil
}

// command renders the export invocation equivalent to the answers given.
func (e *exportFlags) command() string {
	args := []string{"tfc2s3", "export", "--org", e.org}
	if e.hostname != tfc.DefaultHostname {
		args = append(args, "--hostname", e.hostname)
	}
	if len(e.tags) > 0 {
		args = append(args, "--tag", strings.Join(e.tags, ","))
	}
	if len(e.include) > 0 {
		args = append(args, "--workspace", strings.Join(e.include, ","))
	}
	if len(e.exclude) > 0 {
		args = append(args, "--exclude", strings.Join(e.exclude, ","))
	}
	args = append(args, "--to", e.dest)
	if e.opts.KeyTemplate != "" && e.opts.KeyTemplate != export.DefaultKeyTemplate {
		args = append(args, "--key", e.opts.KeyTemplate)
	}
	if e.s3.Profile != "" {
		args = append(args, "--profile", e.s3.Profile)
	}
	if e.s3.Region != "" {
		args = append(args, "--region", e.s3.Region)
	}
	if e.s3.SSE != "" {
		args = append(args, "--sse", e.s3.SSE)
	}
	if e.s3.KMSKeyID != "" {
		args = append(args, "--kms-key-id", e.s3.KMSKeyID)
	}
	if e.opts.History {
		args = append(args, "--history")
	}
	if e.opts.Lock {
		args = append(args, "--lock")
	}
	if e.opts.DryRun {
		args = append(args, "--dry-run")
	}
	if e.set["concurrency"] {
		args = append(args, "--concurrency", strconv.Itoa(e.opts.Concurrency))
	}
	if e.noInput {
		args = append(args, "--no-input")
	}
	for i, arg := range args {
		args[i] = shellQuote(arg)
	}
	return strings.Join(args, " ")
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=,@+", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
