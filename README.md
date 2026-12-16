# tfc2s3

Copy Terraform state out of HCP Terraform (Terraform Cloud) or Terraform
Enterprise and into an S3 bucket, for every workspace in an organization at
once.

HashiCorp's own `tf-migrate` only moves state *into* HCP Terraform, and
`terraform init -migrate-state` does not migrate out of a `cloud` block.
tfc2s3 covers the way out: it reads each workspace's state through the API,
checks it, and writes it to the object key your S3 backend will read.

> **Provided as-is.** Production Engineering at Kajabi built tfc2s3 to make
> moving off Terraform Cloud to another platform easier, and shares it to aid
> in backing up state. It comes with no warranty and no promise of support:
> issues and pull requests are welcome, but may not get a reply. See
> [LICENSE](LICENSE).
>
> **Status: early.** The guided walk-through, `list` and `export` work, but
> uploads to S3 have had little real-world use so far. Rehearse with
> `--dry-run`, turn on bucket versioning, and check a copy before you rely on
> it. Rewriting `cloud {}` blocks, migrating variables and replacing runs are
> not automated; see [What this does not migrate](#what-this-does-not-migrate).

## Install

```sh
go install github.com/Kajabi/tfc2s3@latest
```

Or build from a checkout:

```sh
go build -o tfc2s3 .
```

## Quick start

Run it with no arguments and it walks you through the whole thing:

```sh
tfc2s3
```

![The guided walk-through: signing in, choosing workspaces, reviewing and copying](docs/demo.gif)

The walk-through:

1. **Signs you in to Terraform Cloud.** If it finds no token, or the one it
   finds is rejected, it tells you where to create one, takes it at a hidden
   prompt, checks it, and offers to save it where `terraform login` would.
2. **Lets you choose workspaces**: all of them, those with a tag, or a
   hand-picked set.
3. **Checks the destination.** It shows which AWS account you are signed in
   to, confirms the bucket is reachable, and warns if versioning is off. If
   you have no working AWS credentials it offers your configured profiles,
   or a one-off paste of access keys that is never written to disk.
4. **Asks rehearsal or cutover**, and whether to keep state history.
5. **Shows a summary and waits for your go-ahead**, with the option of a dry
   run first. When it finishes it prints the equivalent `tfc2s3 export`
   command, so the next run needs no questions.

Every answer can be given as a flag instead (`tfc2s3 wizard --org acme --to
s3://bucket`), and anything given as a flag is not asked. Press Ctrl-C at
any prompt to stop; nothing is changed until you confirm at the end.

| | |
|---|---|
| **A token is asked for only if none works.** Input is hidden. ![Token prompt](docs/token.png) | **Choose workspaces** by tag, by hand, or all of them. ![Choosing workspaces by tag](docs/workspaces.png) |
| **Review before anything is written.** ![Review summary](docs/review.png) | **A dry run, then the copy**, then the command to repeat it. ![Finished copy](docs/done.png) |

### Try it without an account

The recording above runs against a demo server that ships with the source. It
serves a made-up organization, so you can walk through tfc2s3 without
Terraform Cloud credentials or any real infrastructure:

```sh
go run ./internal/tfctest/demo &
tfc2s3 --hostname http://localhost:8765     # when asked for a token: test-token
```

Give it a local folder as the destination and nothing leaves your machine.

## Authentication

tfc2s3 looks in the usual places first and only asks when it finds nothing
that works:

| For | Looked up in |
|---|---|
| HCP Terraform | `TFE_TOKEN`, then `TF_TOKEN_<hostname>` (e.g. `TF_TOKEN_app_terraform_io`), then the credentials file written by `terraform login` |
| AWS | `--profile`, then the standard credential chain: `AWS_PROFILE`, SSO, environment variables, instance or task role |

To create a Terraform Cloud token, either run `terraform login`
(`terraform login <hostname>` for Terraform Enterprise), or:

1. Open <https://app.terraform.io/app/settings/tokens> (your user icon →
   **Account settings** → **Tokens**). On Terraform Enterprise, the same
   page on your own host.
2. Choose **Create an API token**, name it, and pick an expiration.
3. Copy the token. It is shown only once.

Paste it when tfc2s3 asks, or set it as `TFE_TOKEN`. The token needs read
access to the workspaces and their state versions. `--lock` additionally
needs permission to lock workspaces.

In a terminal, `list` and `export` ask for whatever is missing too: a token,
the organization, the destination, AWS credentials. In a script, in CI
(`CI` set), with input piped, or with `--no-input`, tfc2s3 never asks. It
exits with a message saying what to set.

Set `ACCESSIBLE=1` for plain line-by-line prompts that work with screen
readers. Set `NO_COLOR`, or pass `--no-color`, to turn color off.

## Scripted use

### See what you have

```sh
tfc2s3 list --org my-org
tfc2s3 list --org my-org --tag repo:infra --workspace '*-prod'
```

Prints each workspace with its resource count, Terraform version, execution
mode, lock state, VCS repository, working directory and tags. Add `--json`
for machine-readable output.

### Copy state

```sh
# What would be copied, and where to. Reads only.
tfc2s3 export --org my-org --to s3://my-tfstate-bucket/tfc --dry-run

# Copy the current state of every workspace.
tfc2s3 export --org my-org --to s3://my-tfstate-bucket/tfc

# Also keep every earlier state version.
tfc2s3 export --org my-org --to s3://my-tfstate-bucket/tfc --history
```

`export` never modifies or deletes anything in HCP Terraform unless you pass
`--lock`. It is safe to run repeatedly; each run overwrites the objects with
the workspace's current state, so enable versioning on the bucket.

| Flag | Meaning |
|---|---|
| `--to` | `s3://bucket[/prefix]`, or a local directory |
| `--key` | Object key template. Default `{{.Workspace}}/terraform.tfstate` |
| `--tag`, `--workspace`, `--exclude` | Select workspaces by tag or name glob |
| `--history` | Also copy earlier state versions to `<key>.history/<serial>-<id>.tfstate` |
| `--lock` | Lock each workspace before reading it, and leave it locked |
| `--dry-run` | Report without downloading or writing |
| `--sse`, `--kms-key-id` | `AES256` or `aws:kms`; default is the bucket's own setting |
| `--profile` | AWS profile to use |
| `--region` | Bucket region (detected automatically if omitted) |
| `--concurrency` | Workspaces copied in parallel (default 4) |
| `--hostname` | Terraform Enterprise host (default `app.terraform.io`) |
| `--json` | Print one result per workspace as JSON on stdout |
| `--no-input` | Never ask questions; fail if something is missing |

Run `tfc2s3 export -h` for the same list with examples. A mistyped command or
flag gets a suggestion (`unknown flag --tagg. Did you mean --tag?`).

While it copies, tfc2s3 shows a progress bar with the workspaces in flight
and the time so far, and says so when Terraform Cloud rate-limits it rather
than looking stuck. In Ghostty, Windows Terminal and iTerm2 3.6.6 or later
the terminal's own progress indicator (in the tab or taskbar) follows along.
When it finishes:

- the summary gives the counts, the total size and how long it took;
- if any workspace failed, the failures are listed again and the command
  that retries only those is printed;
- after a copy to S3, it prints the `backend "s3"` block that reads one of
  the files it just wrote, with the bucket, key and region filled in.

The exit status is non-zero if any workspace failed. A workspace that has
never had a run has no state; it is reported as `no state` and is not a
failure.

Every downloaded file is checked before it is written: it must parse as a
state file and its `serial` must match the one the API reported. Objects in
S3 carry the workspace, state version ID, serial, lineage and Terraform
version as metadata.

### Shell completion

```sh
echo 'source <(tfc2s3 completion zsh)' >> ~/.zshrc      # or bash
tfc2s3 completion fish > ~/.config/fish/completions/tfc2s3.fish
```

Completes commands and flags, and, using your saved Terraform Cloud token,
the values of `--org`, `--tag`, `--workspace` and `--exclude`. Names are
looked up from the organization given by `--org` or `TF_CLOUD_ORGANIZATION`
and remembered for five minutes in your user cache directory.

### Choosing keys

The `--key` template decides where each state lands, so pick the layout your
new backend configuration expects. Available fields: `.Workspace`, `.Org`,
`.WorkspaceID`, `.WorkingDirectory` (leading and trailing slashes removed)
and `.Tags`.

One state per configuration, each with its own `key`:

```sh
tfc2s3 export --org my-org --to s3://my-tfstate-bucket --key '{{.Workspace}}/terraform.tfstate'
```

```hcl
terraform {
  backend "s3" {
    bucket = "my-tfstate-bucket"
    key    = "network-prod/terraform.tfstate"
    region = "us-east-1"
  }
}
```

One configuration with several CLI workspaces: the S3 backend stores a
non-default workspace at `<workspace_key_prefix>/<workspace>/<key>`, and
`workspace_key_prefix` defaults to `env:`.

```sh
tfc2s3 export --org my-org --workspace 'services-*' --to s3://my-tfstate-bucket \
  --key 'env:/{{.Workspace}}/services/terraform.tfstate'
```

tfc2s3 refuses a template that would give two workspaces the same key.

## Cutting a workspace over

1. **Rehearse.** Run `export` without `--lock` and confirm the objects land
   where you expect.
2. **Stop runs.** Make sure no run is queued or applying.
3. **Final copy.** Run `export --lock` for the workspaces you are moving.
   The lock keeps anything from writing state after the copy. If a workspace
   was already locked, tfc2s3 says so: confirm it is not held by a run.
4. **Switch the backend.** Replace the `cloud {}` block with `backend "s3"`
   and run `terraform init -reconfigure`.
5. **Verify.** `terraform plan` should report no changes.
6. Leave the old workspace locked until you are confident, then delete it.

## What this does not migrate

State is only part of leaving HCP Terraform. You still need to handle:

- **Runs.** VCS-driven and agent-executed workspaces need something else to
  run plan and apply (CI, Atlantis, and so on).
- **Variables.** Workspace and variable-set values are not copied. Sensitive
  values cannot be read back through the API at all.
- **Locking.** S3-native locking (`use_lockfile`) needs Terraform 1.10 or
  later. Older versions need a DynamoDB lock table.
- **Cross-workspace references.** `terraform_remote_state` with
  `backend = "remote"` and `tfe_outputs` data sources must be repointed.
- **Everything else in the workspace.** Run triggers, notifications, team
  access, policy sets.
- **Terraform version.** State written by a newer Terraform cannot be read
  by an older one. Keep using each workspace's version (shown by `list`).

## Security

State files contain secrets in plain text. Use a private bucket with
versioning, default encryption and a narrow bucket policy. When exporting to
a local directory, files are created with mode `0600`; delete them when you
are done.

The API token is sent only to the host you name with `--hostname` and, for
HCP Terraform, to the `*.terraform.io` host that serves state downloads.

To report a vulnerability in tfc2s3 itself, see [SECURITY.md](SECURITY.md).

## Development

```sh
go test ./...
```

Tests run against in-process fakes of the HCP Terraform API and S3, with
scripted answers standing in for the prompts; they need no credentials and no
network.

To re-record the GIF and screenshots after changing the interface, with
[vhs](https://github.com/charmbracelet/vhs) installed:

```sh
go build -o tfc2s3 . && go run ./internal/tfctest/demo &
vhs docs/demo.tape
```

## License

MIT. See [LICENSE](LICENSE).
