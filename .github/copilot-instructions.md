# Copilot code review: how to review this repository

`nat-zero` is intentionally **minimal and simple**: a small Terraform module plus a single-concurrency Go Lambda that manages ephemeral NAT instances. This file defines what a review here is for. Report what is concretely wrong, not what could be engineered differently.

## Report only defects this diff introduces

A finding must name a concrete failure: an input or state, and the wrong result, crash, security exposure, resource leak, broken deploy, or failing test that follows. Report it only if this pull request introduces it or makes it worse.

Do not report:

- Formatting, lint, types, import order, or naming. Pre-commit and CI enforce these on every push.
- Wording or structure preferences in documentation, comments, or commit and PR text.
- Speculative hardening ("consider also…", "it might be safer to…", rare multi-deployment/custom-AMI/partial-API-failure hypotheticals) without a concrete defect in normal use.
- Requests to add extra AWS services, state stores, custom user-data scripts, or complex state machines that violate `nat-zero`'s simplicity.
- Problems in code this diff does not touch.
- Generated files and `terraform-docs` sections checked by CI.

## Review the code, nothing else

Your subject is the code and configuration in the diff. Do not raise issues about:

- The PR title or description.
- Setup outside the repository (AWS accounts, IAM OIDC roles, GitHub environments, secrets).
- Whether a change needs manual testing or post-merge verification; CI runs unit, Terraform, and live AWS Terratest suites.
- Who else should look at it.

## Severity

- **High**: exploitable security issue, unintended destruction of live infrastructure/EIPs in normal use, or a change that breaks `terraform apply`/`destroy` or the primary NAT traffic path.
- **Medium**: wrong behaviour a user or operator would hit in normal use.
- **Low**: a real defect with a narrow trigger. A suggestion is not a defect; put it in the summary as a non-blocking note, not as an issue.

Only High blocks approval. Raise Medium and Low as comments or non-blocking notes.

## Converge across rounds

On a re-review after a push:

1. Check each issue you raised before, and mark it resolved if the push addresses it.
2. Raise new issues only on lines the push changed, or for a High-severity defect you missed.
3. Do not raise new Medium/Low issues or new hypotheticals on unchanged lines.

## Approving

This repository uses your review as its independent approval, so give a decision on every pull request: **approve unless you find a High-severity defect**.

- Approve when the only findings are Medium or Low. List them in the summary as non-blocking notes; do not withhold approval for them.
- Withhold approval only for a High-severity defect, and state in one line what must change for you to approve.
- On a re-review, approve once every High-severity issue you raised is fixed.
