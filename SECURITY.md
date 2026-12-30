# Security Policy

## Reporting a Vulnerability

Please report security issues privately using
[GitHub Security Advisories](https://github.com/teerakarna/candor/security/advisories/new) for this
repository, rather than opening a public issue.

If you're unable to use Security Advisories, email 21040807+teerakarna@users.noreply.github.com
with a description of the issue and steps to reproduce.

Please do not disclose the issue publicly until it has been addressed.

## Scope

Candor ingests untrusted signal data (log lines, alert payloads, image metadata) that feeds into
LLM prompts. The main areas of security interest are:

- **Prompt injection**: anything that lets ingested telemetry alter the model's output shape
  rather than only its narrative content. Enrichment output (`internal/llm`) is grammar-constrained
  to a fixed hypotheses schema via the Anthropic API's structured outputs (see
  `internal/llm/anthropic`'s package doc) — there is no free-form output path for injected content
  to escape through. Action-taking (`ProposePullRequest`, shipped in `v0.1.0`) keeps the same
  constraint: the model's recommended action is read from the fixed catalog on `Hypothesis`, never
  executed directly, and a pull request only opens once the fix is independently, mechanically
  re-derived from the raw signal (`FindingReconciler.ComputeFix`): the tag is the one a signed
  webhook delivery named, for the image the policy names, in the repo of the policy whose secret
  signed it.
  The model's own output never authorizes a write on its own.
- **Webhook replay**: the signature on an inbound webhook delivery covers only its body, and a
  delivery carries no timestamp or nonce. Anyone who captures one can send it again, and it is
  accepted for as long as the policy's secret stays the same. A replay cannot change the content,
  but it can put an old severity, summary or `fixedImage` back on a Finding, or reopen a resolved
  one, and that can lead to a pull request. An old delivery below the policy's `minSeverity` can
  also mark a current Finding resolved, which hides a real problem and holds back its pull request
  until the sender reports it again. The limits on a pull request still apply: the model has to
  recommend it, the budgets count it, a tag that is known to be older than the one in the file is
  not proposed, nor is one whose pull request was already closed or merged, and a person has to
  merge it. The receiver serves plain HTTP, so keep it inside the cluster or put TLS
  in front of it, and rotate the secret if a delivery may have leaked.
- **RBAC scope creep**: the operator's ServiceAccount is read-only by default; any change that
  grants it broader permissions is a security-relevant change, not a routine one.
- **Secrets handling**: the LLM API key (`ANTHROPIC_API_KEY`, sourced from the `candor-llm` Secret's
  `anthropic-api-key` key — see `charts/chart/values.yaml`'s `manager.env`), webhook URLs, and
  GitOps repo credentials. The key is optional at the Kubernetes level (`optional: true` on the
  `secretKeyRef`) precisely so a missing secret degrades to "no enrichment" rather than blocking
  pod startup - never treat a missing key as something to work around by relaxing that.
- **The GitOps write path**: anything that could cause a proposed pull request to be merged or
  applied without human review.
