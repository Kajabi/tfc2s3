# Security

tfc2s3 handles Terraform state, which holds secrets in plain text, and the
credentials that reach it. Reports of problems in how it does that are
welcome.

## Reporting a vulnerability

Please do not open a public issue. Use GitHub's private reporting instead:
on this repository, open the **Security** tab and choose **Report a
vulnerability**. That reaches the maintainers without making the details
public.

Include what you ran, what happened, and what you expected. Never include a
real token, access key or state file; redact them.

tfc2s3 is provided as-is and maintained on a best-effort basis, so there is
no guaranteed response time. Fixes are made on `main`; there are no
maintained older versions.

## What counts

- The API token, AWS credentials or state contents being sent anywhere other
  than the Terraform Cloud host you named, its state download host, and the
  destination you chose.
- Secrets written to disk where you did not ask for them, or with
  permissions wider than the owner.
- Secrets printed to the terminal, to logs or in error messages.
- A state file being written that differs from what Terraform Cloud served.
