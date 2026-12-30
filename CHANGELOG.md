# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.4.0](https://github.com/teerakarna/candor/compare/v0.3.5...v0.4.0) (2026-12-30)


### Added

* **gitops:** propose the fixed image a webhook sender names ([#235](https://github.com/teerakarna/candor/issues/235)) ([5430de4](https://github.com/teerakarna/candor/commit/5430de4fd088cb2e47b2dc0710c6c99b2bf90419)), refs [#223](https://github.com/teerakarna/candor/issues/223)


### Fixed

* **gitops:** continue failed pull requests, share duplicates and keep the file's formatting ([#233](https://github.com/teerakarna/candor/issues/233)) ([86de0d6](https://github.com/teerakarna/candor/commit/86de0d6c382fc2483fbbd73a6a60391b2daa8402))

## [0.3.5](https://github.com/teerakarna/candor/compare/v0.3.4...v0.3.5) (2026-12-18)


### Fixed

* **gitops:** keep every document when patching a multi-document file ([#222](https://github.com/teerakarna/candor/issues/222)) ([0319b96](https://github.com/teerakarna/candor/commit/0319b96eca3e9ccb0e80129fca767ebe36e911ce)), closes [#220](https://github.com/teerakarna/candor/issues/220)
* **gitops:** stop proposing a package's fixed version as the image tag ([#224](https://github.com/teerakarna/candor/issues/224)) ([7a07266](https://github.com/teerakarna/candor/commit/7a07266fecd535781662efae340aacbdde476d72)), closes [#216](https://github.com/teerakarna/candor/issues/216)
* **gitops:** write a patched image tag as a string ([#219](https://github.com/teerakarna/candor/issues/219)) ([3a6d40e](https://github.com/teerakarna/candor/commit/3a6d40eebe38fdf054cec4c75b15d6590987b08d)), closes [#217](https://github.com/teerakarna/candor/issues/217)

## [0.3.4](https://github.com/teerakarna/candor/compare/v0.3.3...v0.3.4) (2026-12-13)


### Fixed

* **gitops:** propose a fix only for valid image references ([#215](https://github.com/teerakarna/candor/issues/215)) ([cbbea49](https://github.com/teerakarna/candor/commit/cbbea4979bc1883dbac653864cbe2dc22cae6c4a)), closes [#209](https://github.com/teerakarna/candor/issues/209)

## [0.3.3](https://github.com/teerakarna/candor/compare/v0.3.2...v0.3.3) (2026-12-13)


### Fixed

* **dev:** make dev-up deploy the image it built ([#204](https://github.com/teerakarna/candor/issues/204)) ([88137ef](https://github.com/teerakarna/candor/commit/88137efacbcd100db4b08d654eb9625e1829f99b))
* **enrich:** count every billed call once, and none that got no answer ([#213](https://github.com/teerakarna/candor/issues/213)) ([ffbde72](https://github.com/teerakarna/candor/commit/ffbde727fd43ec074ebf2ed818b83ed9e40cd35d))
* **gitops:** keep scanner and model text out of the PR description's markup ([#210](https://github.com/teerakarna/candor/issues/210)) ([ab41664](https://github.com/teerakarna/candor/commit/ab416646a95bcde4167f84082abc24a3eae95815))

## [0.3.2](https://github.com/teerakarna/candor/compare/v0.3.1...v0.3.2) (2026-12-11)


### Fixed

* **enrich:** bound retries of unusable answers and make empty answers visible ([#199](https://github.com/teerakarna/candor/issues/199)) ([46b0761](https://github.com/teerakarna/candor/commit/46b0761f07bc324919204b1462baf2117a5d695e))

## [0.3.1](https://github.com/teerakarna/candor/compare/v0.3.0...v0.3.1) (2026-12-11)


### Fixed

* **deps:** bump Go to 1.27.5 and golang.org/x/net to v0.64.0 ([#196](https://github.com/teerakarna/candor/issues/196)) ([5e3bad8](https://github.com/teerakarna/candor/commit/5e3bad867c90357ea8a191c6fa1f0aaa8db66707))
* **llm:** bound hypothesis text and backend response size ([#195](https://github.com/teerakarna/candor/issues/195)) ([7250526](https://github.com/teerakarna/candor/commit/7250526566c0ea20ed0766040b2ba077163e6c4c)), closes [#174](https://github.com/teerakarna/candor/issues/174)
* **release:** scan and sign the image before tagging it ([#182](https://github.com/teerakarna/candor/issues/182)) ([2f6c848](https://github.com/teerakarna/candor/commit/2f6c848c24a9d0478aadd78bee27b5e09176ecfd))

## [0.3.0](https://github.com/teerakarna/candor/compare/v0.2.0...v0.3.0) (2026-11-25)


### Added

* break findings down by scanner and resource kind ([#144](https://github.com/teerakarna/candor/issues/144)) ([a5fadf0](https://github.com/teerakarna/candor/commit/a5fadf016ae40c50dbf30a005322185ba2e0ce4f))
* calmer dashboard layout, fewer panels, quieter colour ([#135](https://github.com/teerakarna/candor/issues/135)) ([5ff6743](https://github.com/teerakarna/candor/commit/5ff67430a6087e94646ce6f25273c8d23830cae7))
* dashboard refinement pass ([#121](https://github.com/teerakarna/candor/issues/121)) ([43837a1](https://github.com/teerakarna/candor/commit/43837a1cd8a8eca1e65575e9a622ac7a9a076c4e))
* **eval:** CANDOR_EVAL_DUMP keeps each model's answer next to its score ([#154](https://github.com/teerakarna/candor/issues/154)) ([92739e3](https://github.com/teerakarna/candor/commit/92739e35dcc6cfd80d5eb4002445d6cdc82cedb5))
* **eval:** compare several Ollama models over repeated runs ([#139](https://github.com/teerakarna/candor/issues/139)) ([f2c1c5e](https://github.com/teerakarna/candor/commit/f2c1c5e17ef8922a701f0e31b732efff2c898ab1))
* fix pull request table on the dashboard (candor_finding_pull_request_info) ([#136](https://github.com/teerakarna/candor/issues/136)) ([2e64702](https://github.com/teerakarna/candor/commit/2e64702bcc0801121c11c4fb34f808a2db0b777a))
* fixture suite + scoring harness, Anthropic baseline ([#109](https://github.com/teerakarna/candor/issues/109)) ([346db57](https://github.com/teerakarna/candor/commit/346db5749b7d00d3d2ea9cf6e736832781602915))
* PR body states the verification loop and adds fingerprint traceability ([#123](https://github.com/teerakarna/candor/issues/123)) ([adff0a9](https://github.com/teerakarna/candor/commit/adff0a917654e85f68ebff760a94865ec11f73fe))
* record LLM token usage and show it on the dashboard ([#137](https://github.com/teerakarna/candor/issues/137)) ([afc1eb5](https://github.com/teerakarna/candor/commit/afc1eb57369843ed29919ce4181b0d269ef82a72))
* rewrite dashboard for a non-engineer audience ([#129](https://github.com/teerakarna/candor/issues/129)) ([a6af1ee](https://github.com/teerakarna/candor/commit/a6af1ee55960ddeea81d0b95a8909da98d6eeddd))
* run the fixture suite against Ollama candidates ([#110](https://github.com/teerakarna/candor/issues/110)) ([32ef4ba](https://github.com/teerakarna/candor/commit/32ef4ba7ab8e94c2790a3e74fbcf34adf179da04))
* sign release binaries individually, not just via checksums.txt ([#127](https://github.com/teerakarna/candor/issues/127)) ([52b666a](https://github.com/teerakarna/candor/commit/52b666affc04fb7688b81ca6b12a9334b51bd107))
* surface recommended action and confidence on Finding ([#122](https://github.com/teerakarna/candor/issues/122)) ([d4e6a04](https://github.com/teerakarna/candor/commit/d4e6a04898d11e896f6c42e2b1b933a912a21cc6))


### Fixed

* **ci:** skip release compare links in the link check ([#180](https://github.com/teerakarna/candor/issues/180)) ([adc767c](https://github.com/teerakarna/candor/commit/adc767c1f56c08d35ce3d384388c00f2331698ac))
* **deps:** bump Go to 1.27.4 and golang.org/x/net to v0.63.0 ([#179](https://github.com/teerakarna/candor/issues/179)) ([7e292f2](https://github.com/teerakarna/candor/commit/7e292f2e469ae3d8291a11c093e4327148a0be71))
* **deps:** bump golang.org/x/net to v0.60.0 to clear govulncheck ([#105](https://github.com/teerakarna/candor/issues/105)) ([eefc9d4](https://github.com/teerakarna/candor/commit/eefc9d49feab6798b1e3d2acc0b43be96b65c6a0))
* **eval:** compare models on action accuracy, mark cause accuracy informational ([#157](https://github.com/teerakarna/candor/issues/157)) ([69fa950](https://github.com/teerakarna/candor/commit/69fa950c7fa22fde2174705220f16b96cb6c8efc))
* **eval:** multi-run report lists the distinct error messages ([#158](https://github.com/teerakarna/candor/issues/158)) ([3900fbf](https://github.com/teerakarna/candor/commit/3900fbf67a434cafa940c0268bd401bf1a82c82b))
* **llm:** disable thinking for the default Anthropic model ([#177](https://github.com/teerakarna/candor/issues/177)) ([b8a984d](https://github.com/teerakarna/candor/commit/b8a984d796f022b9403ab910719c0aed333fa06b))
* **llm:** make the Anthropic backend work against the live API ([#171](https://github.com/teerakarna/candor/issues/171)) ([e38e3d4](https://github.com/teerakarna/candor/commit/e38e3d4daebc043ebef4376136638ac3b8f50967))
* **release:** start the release build when release-please creates a tag ([#178](https://github.com/teerakarna/candor/issues/178)) ([9dacdd7](https://github.com/teerakarna/candor/commit/9dacdd7e922c581fd930e3089f7bdebd066143e3))
* **release:** stop skip-github-release from silently dropping the tag ([#98](https://github.com/teerakarna/candor/issues/98)) ([87b0c37](https://github.com/teerakarna/candor/commit/87b0c3724c5d009f36fdae31071041d65ab1699f))
* scope dependabot-automerge permissions to job level, enable branch-protection read for Scorecard ([#125](https://github.com/teerakarna/candor/issues/125)) ([534af93](https://github.com/teerakarna/candor/commit/534af9399bb3bcd78741503233d8706f31b91963))

## [0.2.0](https://github.com/teerakarna/candor/compare/v0.1.0...v0.2.0) (2026-09-30)


### Added

* add GitLab GitOps backend (slice 11) ([#89](https://github.com/teerakarna/candor/issues/89)) ([de8514d](https://github.com/teerakarna/candor/commit/de8514d778a47a1d4af9d7c5d3889739c33f6564))
* automate versioning with release-please ([#96](https://github.com/teerakarna/candor/issues/96)) ([f8d81b6](https://github.com/teerakarna/candor/commit/f8d81b65d71f4de73c23e2bb838bf577639eb0d5))
* generic webhook signal receiver, completing slice 10 ([#65](https://github.com/teerakarna/candor/issues/65)) ([abac8c6](https://github.com/teerakarna/candor/commit/abac8c6afd4f1e8abe43321d299227dde206969b))
* Ollama LLM backend with backend-agnostic action validation ([#56](https://github.com/teerakarna/candor/issues/56)) ([046904e](https://github.com/teerakarna/candor/commit/046904eef70f279f9dfdb2ffa6ae162feb44bdf8))

## [Unreleased]

## [0.1.0] - 2026-09-24

First tagged release. Slices 1-9 of the delivery plan in `docs/design.md`: signal ingestion,
bounded LLM enrichment, suppression, the verification loop, notifications, and the GitOps pull
request action with all of its brakes. Deliberately `v0.1.0`, not `v1.0.0` - the CRD shapes are
still `v1alpha1` and may change, and nothing here has yet been run against a production cluster.

### Added

- Project scaffolding (kubebuilder), CI, OSS boilerplate, release automation, repo governance.
- `SignalPolicy` and `Finding` CRDs with real fields (deterministic slice only — no LLM yet).
  `Suppression` remains scaffolded, not yet implemented (a later slice).
- First signal provider: Trivy Operator `VulnerabilityReport` → `Finding`, gated by a
  `SignalPolicy` in the same namespace. Read-only RBAC on the external CRD; skips registering
  itself (rather than crashing the manager) if Trivy Operator isn't installed.
- Content-addressed fingerprinting (`Finding.status.fingerprint`): the core cost-accountability
  mechanism (docs/design.md pillar 2). Re-ingesting unchanged content never looks new, and content
  actually changing makes a settled Finding "need enrichment" again. No LLM call exists yet to
  gate (slice 4) - this slice proves the mechanism the real gate gets built directly on top of.
- LLM enrichment (`internal/llm`, `internal/llm/anthropic`): `FindingReconciler` calls Anthropic
  exactly once per distinct fingerprint, gated by the mechanism from the previous entry - the
  actual "N reconciles, one call" claim is now a passing test, not just a design intention.
  Response is grammar-constrained to ranked hypotheses with confidence via Anthropic's structured
  outputs - never a single asserted cause, and no free-form output path for injected scanner data
  to escape through. Opt-in: no `ANTHROPIC_API_KEY` means deterministic findings only, a fully
  supported configuration, not a degraded one.
- Budget ceiling on LLM enrichment spend: `SignalPolicy.spec.budget` (max calls per rolling window,
  optional - unlimited if omitted). On exhaustion, enrichment degrades to deterministic-only
  findings (not an error) and a Warning Event fires on the `SignalPolicy`. Self-observability via
  four Prometheus metrics (`candor_llm_calls_total`, `candor_enrichment_skipped_total`,
  `candor_signalpolicy_budget_calls_used`, `candor_signalpolicy_budget_calls_limit`) exposed on the
  existing manager metrics endpoint - proven with real metric-value assertions, and a test proving a
  budget of 2 caps real LLM calls to exactly 2 across 5 distinct Findings.
- `Suppression` CRD: mute a Finding by its exact content fingerprint (`spec.fingerprint`), with a
  required `spec.reason` and optional `spec.expiresAt`. Exact by construction - if the underlying
  content actually changes, the fingerprint changes too and the Finding resurfaces on its own, no
  separate "resolved" tracking needed. Applies before the LLM gate, so it works even with no LLM
  configured. `FindingReconciler` now watches `Suppression` objects directly, so create/edit/delete
  takes effect immediately rather than waiting on the next unrelated Finding event.
- Verification loop: `Finding.status.verificationOutcome` (StillPresent/Resolved/Recurred),
  re-checked by `internal/signal.Ingest` every time a Finding's source is reconciled. A Trivy
  `VulnerabilityReport` that drops to zero vulnerabilities (or below every `SignalPolicy`'s
  threshold) now resolves its Finding instead of leaving it showing stale severity forever; a
  resolved Finding whose source produces a real signal again is marked Recurred. Published as
  `candor_verification_transitions_total` (by outcome) - the resolved:recurred ratio over time is
  Candor's accuracy signal.
- Grafana dashboard (`charts/chart/files/grafana-dashboard.json`), shipped as a ConfigMap behind
  `grafanaDashboard.enabled` (off by default), labelled for the kube-prometheus-stack Grafana
  sidecar to auto-discover. Plots LLM calls, enrichment skipped by reason, verification
  transitions, budget usage, and the enrichment-calls-avoided ratio.
- Generic webhook sink (`internal/notify`) + periodic digest: `SignalPolicy.spec.webhook.url`
  (optional, one URL per namespace) drives both an immediate notification on a Finding created,
  resolved, or recurred, and a periodic per-namespace digest (`CANDOR_DIGEST_INTERVAL`, default
  24h) tallying Findings by verification outcome and severity. Both are best-effort - a failure is
  logged and counted (`candor_webhook_sends_total`), never returned as an error.
- `candor_findings_current{namespace,severity,outcome}`: a live gauge (Prometheus `Collector`,
  computed fresh on every scrape from the manager's cached client, not a package-level counter
  like every other metric here) reporting how many Findings currently exist per severity and
  verification outcome. None of the existing metrics could answer "how many findings are open
  right now" - they're all transition counters or self-observability. This is the metric behind
  the redesigned dashboard's landing status tiles.
- `candor_verification_transitions_total` now also carries a `severity` label (previously
  `outcome` only), so Resolved/Recurred can be broken down per severity, not just in aggregate.
- Redesigned Grafana dashboard: leads with four colour-coded severity tiles (Critical/High/Medium/
  Low), each split into three stacked bands - Outstanding, Resolved (7d), Recurred (7d) - so the
  first thing an operator sees is what needs action, what's been taken care of, and what's come
  back, not Candor's own cost metrics. `Resolved`/`Recurred` counts are floored (`floor(...)`),
  not rounded: `increase()` over a partial window can extrapolate a fractional value, and rounding
  up would claim an event happened that isn't actually confirmed yet. Historical trends and
  cost/operator-health panels (LLM calls, budget usage, enrichment-avoidance ratio) are still
  present, grouped under labelled rows, as drill-down rather than the first view.

- `ProposePullRequest` (slice 9), the first mechanism that writes anything outward: the LLM
  recommends `Notify` or `ProposePullRequest` per hypothesis (grammar-constrained to that closed
  catalog - it never authorizes a write on its own), but `internal/gitops.ComputeFix`
  independently, mechanically verifies a fix actually exists before anything happens - for a Trivy
  `VulnerabilityReport`, only when every reported vulnerability agrees on one `fixedVersion`. No
  such fix, no PR, regardless of what the model recommended. `internal/gitops.GitHubOpener` opens
  the PR: branches, patches one YAML path, commits, and carries the finding plus ranked hypotheses
  in the PR body - "the pull request is also a report."
- `SignalPolicy.spec.gitOpsRepo` + `spec.pullRequestBudget`: the per-namespace cap on
  `ProposePullRequest`. Unlike the LLM budget, omitting it never means unlimited - a conservative
  built-in default (1 PR/24h) applies instead, so the action can't ship without a brake in the same
  change (docs/design.md, "every accelerator ships with its brake").
- `OperatingPolicy`: Candor's first cluster-scoped CRD, a deliberate singleton. Its
  `spec.pullRequestRateLimit` bounds `ProposePullRequest` across every namespace, checked in
  addition to and after the per-namespace budget - a namespace comfortably under its own cap can
  still be refused once the cluster-wide ceiling is spent by everyone else. Unlike every other
  budget here, no `OperatingPolicy` existing at all denies rather than defaulting to a number -
  there's no object to persist a count against, so allowing anyway would just be an uncounted brake.
- `OperatingPolicy.spec.mode` (`Active`/`Audit`): the CRD-reachable panic switch, checked before
  either budget or the fix computation, so flipping to `Audit` is a genuine full stop, not "still
  counted but not executed". `OperatingPolicyReconciler` emits a `ModeChanged` Event on every real
  transition (visible in status and Events, per the brake definition, not status alone).
- All three brakes above are volume-tested through the real reconciler, not just asserted: N
  distinct Findings against a small per-namespace ceiling, two namespaces each under their own
  budget but exceeding a shared global one, and flipping to `Audit` mid-run rather than starting
  there - the same "prove it holds under real volume" standard
  `TestFindingReconciler_BudgetCostRegression` set for the LLM budget.

### Fixed

- `candor_enrichment_skipped_total{reason=no_llm_configured}` is now actually incremented - it was
  documented in the metric's help text since the budget-ceiling slice but never wired up.
- Pull request budget could be exhausted without ever opening a PR: both new budgets persisted
  their spend the moment they allowed an attempt, not on actual success, so a misconfigured
  `gitOpsRepo` Secret (missing, wrong key) failed identically on every retry and silently burned
  the whole allowance - as low as 1 PR/24h by default - with zero PRs ever opened. The Secret is
  now validated before either budget is touched, and branch creation is idempotent so a retry after
  an earlier partial failure doesn't fail forever either.

### Security

- Dropped a cluster-wide `get` on Secrets from the controller's ClusterRole, caught by Trivy's
  config scan (KSV-0041) before merge - equivalent to cluster-admin in most clusters, since it
  could read every Secret in the cluster, not just the one `gitOpsRepo` needs. A namespace enabling
  `gitOpsRepo` now grants the controller's ServiceAccount a namespaced Role naming that one Secret
  explicitly, the same opt-in-per-namespace posture `SignalPolicy` itself already requires.

### Dev tooling

- CI now imports `charts/chart/files/grafana-dashboard.json` into a real Grafana instance
  (`grafana-dashboard` job) and checks every panel round-trips - catches the file failing to parse
  or the import silently dropping panels. Grafana's save API doesn't validate panel/query
  correctness, so this is a structural check, not full schema validation.
- `hack/grafana-preview/`: a `docker compose` stack (fake metrics generator + Prometheus + Grafana,
  both auto-provisioned) for visually checking the dashboard locally without a real cluster or
  operator - see its README.
- `render-diagrams.yml`: renders `docs-site/docs/assets/*.mmd` and fails the check if the checked-
  in SVG doesn't match, with instructions to regenerate locally. Originally auto-committed the
  render back to the branch; changed after that produced an unsigned bot commit that silently
  blocked merging under this repo's required-signed-commits branch protection, on a completely
  green PR - a bot can't cleanly sign its own commits without a real key in CI, so failing with
  instructions is simpler and just as effective.
- `make dev-up`/`dev-status`/`dev-down`: a persistent local Kind cluster, separate from the
  ephemeral one `make test-e2e` creates and destroys around itself. Installs Candor's CRDs plus the
  pinned Trivy `VulnerabilityReport` CRD (so a hand-crafted report works without a real Trivy
  Operator), builds the image, and deploys it - safe to re-run after a code change to rebuild and
  redeploy onto the same cluster.
- e2e smoke test: applies a real `SignalPolicy` and a schema-validated `VulnerabilityReport`, waits
  for a `Finding` to appear. Every other e2e check proves the manager comes up; this is the first
  one that proves the actual ingest-to-Finding pipeline works, not just that the pod is running.
