/*
Copyright 2026 Albert Asawaroengchai.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
	"github.com/teerakarna/candor/internal/gitops"
	"github.com/teerakarna/candor/internal/llm"
	"github.com/teerakarna/candor/internal/metrics"
	"github.com/teerakarna/candor/internal/provider/webhook"
	"github.com/teerakarna/candor/internal/signal"
)

// conditionSuppressed is the Finding status condition type set while an active Suppression
// matches its current fingerprint (see internal/signal.FindActiveSuppression).
const conditionSuppressed = "Suppressed"

// conditionEnriched reports the outcome of the last LLM enrichment attempt, so "the model gave
// nothing usable" and "the call keeps failing" are visible on the Finding and not only in a log.
const (
	conditionEnriched      = "Enriched"
	reasonEnriched         = "Enriched"
	reasonEnrichmentError  = "EnrichmentError"
	reasonRetryingDaily    = "RetryingDaily"
	reasonRetriesExhausted = "RetriesExhausted"
	reasonPending          = "Pending"
)

// maxEnrichAttempts is how many unusable answers one fingerprint gets in quick succession. After
// that the controller asks at most once per enrichCooldown, up to maxEnrichAttemptsTotal. An
// unusable answer is one that was billed, or has to be assumed billed, and gave nothing to store:
// truncated or malformed content, a request to a hosted provider that was sent and got no
// response (issue #201), or hypotheses that were all dropped (issue #211). These are bounded per fingerprint and
// not left to a requeue backoff, which settles at a call every few minutes for ever. A changed fingerprint starts again from zero. A call that never
// produced an answer (the provider is down, rate limited, or the key is
// wrong) is not counted: it was not billed, and it must keep retrying so enrichment recovers on
// its own when the provider does.
const maxEnrichAttempts = 3

// enrichRetryDelays is how long to wait after the first and second failed call. The delay is
// checked against the time stored on the Finding, since writing the failure to its status
// triggers an immediate reconcile that a requeue delay alone would not hold back.
var enrichRetryDelays = [maxEnrichAttempts - 1]time.Duration{time.Minute, 5 * time.Minute}

// enrichCooldown is the wait between attempts once maxEnrichAttempts have failed. Not giving up
// for good matters when the cause was the environment and has since been fixed (a wrong model
// host, a model that could not produce the schema): the Finding then recovers within a day with
// nobody having to reset it. The price is at most one billed call per stuck Finding per day, up
// to maxEnrichAttemptsTotal.
const enrichCooldown = 24 * time.Hour

// maxEnrichAttemptsTotal is the most unusable answers one fingerprint is ever billed for: the
// quick attempts plus a week of daily ones. After that the model is not asked again until the
// content changes, so the spend on content that can never be enriched is bounded and not merely
// slow. Clearing status.enrichmentFailure by hand gives a fingerprint a fresh set.
const maxEnrichAttemptsTotal = maxEnrichAttempts + 7

// noAnswerRetryBase and noAnswerRetryMax bound the wait after a call that got no answer at all
// (the provider is down, rate limited or unreachable). The wait doubles from the base with each
// call in a row that gets none, up to the max, and the Finding keeps being retried until it is
// answered or resolved. It replaces controller-runtime's own backoff for this case, which starts at
// milliseconds: five calls inside a second do nothing for a provider that is down (issue #200).
const (
	noAnswerRetryBase = 30 * time.Second
	noAnswerRetryMax  = 15 * time.Minute
)

// enrichBudgetRecheck is how soon a Finding is looked at again when the budget held back a call
// it was due to make: a retry after an unusable answer, or another try after the provider gave no
// answer. It is not capped, unlike the attempts on an unusable answer: the budget window ends on
// its own, and each look costs an event and a metric, not a call.
const enrichBudgetRecheck = time.Hour

// enrichRetryDelay is how long to wait after the given number of unusable answers.
func enrichRetryDelay(attempts int32) time.Duration {
	if attempts >= maxEnrichAttempts {
		return enrichCooldown
	}
	return enrichRetryDelays[attempts-1]
}

// maxConditionMessageBytes keeps an error from a backend from filling a condition message.
const maxConditionMessageBytes = 1024

// unpatchableRetryInterval is how long to wait before looking again at a GitOps file that could not
// be patched.
const unpatchableRetryInterval = 10 * time.Minute

// FindingReconciler reconciles a Finding object: when its content needs enrichment (see
// internal/signal.NeedsEnrichment - the gate slice 3 built for exactly this), it calls LLM.Enrich
// and records the result: once when the call works, and a bounded number of times
// (maxEnrichAttemptsTotal, the later ones a day apart) when the model keeps returning an answer
// that cannot be used. When it doesn't, this is a true no-op - no LLM call, no
// write. That's the entire cost-accountability claim in one sentence: unchanged content is never
// re-enriched, no matter how many times this function runs against it.
type FindingReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// LLM enriches Findings. nil means enrichment is disabled (no API key configured) -
	// Reconcile skips enrichment entirely rather than erroring, the same "not configured, so
	// skip" stance internal/provider takes for a missing CRD. A cluster running Candor for
	// deterministic findings only, with no LLM cost at all, is a fully supported configuration,
	// not a degraded one.
	LLM llm.Client

	// GitOps opens the pull request ProposePullRequest carries. nil means that action is never
	// attempted regardless of what a Hypothesis recommends or what SignalPolicy.Spec.GitOpsRepo
	// says - the same "not configured, so skip" stance LLM being nil already takes for enrichment.
	GitOps gitops.Opener

	// ComputeFix derives the fix a pull request carries from the Finding's raw signal, never from
	// the LLM - gitops.ComputeFix in production, which takes the fixed image a webhook sender
	// named (issue #223). nil means there is no fix source, so ProposePullRequest is never
	// attempted - the same "not configured, so skip" stance as GitOps. A Trivy fixedVersion is a
	// package version inside the image, not an image tag, so Trivy findings carry no fix (#216).
	ComputeFix func(context.Context, client.Client, *candorv1alpha1.Finding, *candorv1alpha1.GitOpsRepo) (gitops.Fix, bool, error)

	// Recorder emits Kubernetes Events on state transitions worth an operator's attention (budget
	// exhaustion, a pull request opened or its own budget exhausted). Required if LLM is set - see
	// SetupWithManager.
	Recorder record.EventRecorder

	// Now returns the current time. nil means time.Now; tests set it to step through the retry
	// delays without waiting.
	Now func() time.Time

	// enrichMemo remembers, per Finding, the outcome of the last enrichment call this process made
	// (types.NamespacedName to enrichMemo). The Finding's status is the durable record, but the
	// next reconcile can read it from a cache that has not caught up with the write, or the write
	// can fail. Without this, either case would let a second billed call through.
	enrichMemo sync.Map

	// noAnswer remembers, per Finding, how many calls in a row got no answer and when the next
	// one may be made (types.NamespacedName to noAnswerBackoff). It is kept in memory only: a
	// status write would trigger an immediate reconcile, and a restart starting the waits again
	// from the base costs nothing, since these calls are not billed.
	noAnswer sync.Map
}

// noAnswerBackoff is one Finding's entry in FindingReconciler.noAnswer.
type noAnswerBackoff struct {
	uid         types.UID
	fingerprint string
	failures    int
	notBefore   time.Time
}

// enrichMemo is one Finding's entry in FindingReconciler.enrichMemo: the outcome of the last
// enrichment call this process made for it, complete enough to write to the Finding again.
type enrichMemo struct {
	// uid and fingerprint say which Finding and which content the outcome is for. A memo that
	// matches neither the Finding's UID nor its current fingerprint is discarded.
	uid         types.UID
	fingerprint string

	// settled means the call produced at least one usable hypothesis, so this fingerprint is
	// done. Otherwise failure counts the unusable answers.
	settled    bool
	hypotheses []candorv1alpha1.Hypothesis
	failure    candorv1alpha1.EnrichmentFailure

	// condition is the Enriched condition that goes with the outcome.
	condition metav1.Condition
}

// apply writes the remembered outcome onto finding's status.
func (m enrichMemo) apply(finding *candorv1alpha1.Finding) {
	if m.settled {
		finding.Status.Hypotheses = m.hypotheses
		finding.Status.EnrichedFingerprint = m.fingerprint
		finding.Status.EnrichmentFailure = nil
	} else {
		failure := m.failure
		finding.Status.EnrichmentFailure = &failure
	}
	condition := m.condition
	condition.ObservedGeneration = finding.Generation
	meta.SetStatusCondition(&finding.Status.Conditions, condition)
}

func (r *FindingReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=candor.dev,resources=findings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=candor.dev,resources=findings/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=candor.dev,resources=findings/finalizers,verbs=update
// +kubebuilder:rbac:groups=candor.dev,resources=signalpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=candor.dev,resources=signalpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=candor.dev,resources=suppressions,verbs=get;list;watch
// +kubebuilder:rbac:groups=candor.dev,resources=operatingpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=candor.dev,resources=operatingpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//
// Deliberately no cluster-wide `secrets` RBAC marker here. A ClusterRole granting `get` on
// Secrets at cluster scope is equivalent to cluster-admin in most clusters (Trivy KSV-0041: any
// other Secret in the cluster becomes readable, not just the one this controller actually needs) -
// exactly the kind of unbounded blast radius docs/design.md pillar 1 rules out. Reading
// SignalPolicy.Spec.GitOpsRepo.SecretRef is real least-privilege-by-default: the namespace that
// sets GitOpsRepo grants the controller's ServiceAccount a namespaced Role naming that one Secret,
// the same opt-in-per-namespace posture SignalPolicy itself already requires (see that type's own
// doc comment). Missing RBAC surfaces as a normal Forbidden error on the Get call below, which
// requeues and logs - the same "fail loud, not silent" posture as every other error path here.

func (r *FindingReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	finding := &candorv1alpha1.Finding{}
	if err := r.Get(ctx, req.NamespacedName, finding); err != nil {
		if apierrors.IsNotFound(err) {
			r.enrichMemo.Delete(req.NamespacedName)
			r.noAnswer.Delete(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Suppression is checked regardless of whether an LLM is configured - it's about noise, not
	// LLM spend, so it applies even to a deterministic-findings-only cluster. Checked before
	// anything else so a suppressed Finding never reaches the LLM gate below it.
	suppression, err := signal.FindActiveSuppression(ctx, r.Client, finding.Namespace, finding.Status.Fingerprint)
	if err != nil {
		return ctrl.Result{}, err
	}

	if suppression != nil {
		meta.SetStatusCondition(&finding.Status.Conditions, metav1.Condition{
			Type:               conditionSuppressed,
			Status:             metav1.ConditionTrue,
			Reason:             "Suppressed",
			Message:            suppression.Spec.Reason,
			ObservedGeneration: finding.Generation,
		})
		if err := r.Status().Update(ctx, finding); err != nil {
			return ctrl.Result{}, err
		}
		metrics.EnrichmentSkippedTotal.WithLabelValues("suppressed").Inc()

		result := ctrl.Result{}
		if suppression.Spec.ExpiresAt != nil {
			// Requeue exactly when the Suppression lapses, so the Finding gets re-evaluated (and
			// its condition cleared) without waiting on some other event to touch it first.
			result.RequeueAfter = time.Until(suppression.Spec.ExpiresAt.Time)
		}
		return result, nil
	}

	if meta.FindStatusCondition(finding.Status.Conditions, conditionSuppressed) != nil {
		meta.RemoveStatusCondition(&finding.Status.Conditions, conditionSuppressed)
		if err := r.Status().Update(ctx, finding); err != nil {
			return ctrl.Result{}, err
		}
	}

	if r.LLM == nil {
		metrics.EnrichmentSkippedTotal.WithLabelValues("no_llm_configured").Inc()
		return ctrl.Result{}, nil
	}

	// The budget lives on whichever SignalPolicy governs this Finding's provider in its
	// namespace - same lookup Ingest uses to decide whether to accept a signal at all. If the
	// policy was deleted after ingest (an edge case, not the common path), there's nothing to
	// enforce against - treated as unlimited, same as a policy with no Budget configured. Looked
	// up unconditionally (not only when enrichment is needed): tryProposePullRequest below also
	// needs it, on reconciles where enrichment already happened in an earlier pass (a periodic
	// resync of unchanged content, or retrying a pull request attempt that previously errored) - a
	// namespace-scoped List is negligible next to what this function guards against actually
	// spending (an LLM call, a pull request).
	policy, err := signal.FindPolicy(ctx, r.Client, finding.Namespace, finding.Spec.Source.Provider)
	if err != nil {
		return ctrl.Result{}, err
	}

	if signal.NeedsEnrichment(finding) {
		if res, stop, err := r.enrichFinding(ctx, req.NamespacedName, finding, policy); stop {
			return res, err
		}
	} else {
		// The status this process wrote is visible again, so the in-memory copy has done its job.
		r.enrichMemo.Delete(req.NamespacedName)
		r.noAnswer.Delete(req.NamespacedName)
		metrics.EnrichmentSkippedTotal.WithLabelValues("not_needed").Inc()
	}

	policy, err = r.pullRequestPolicy(ctx, finding, policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	err = r.tryProposePullRequest(ctx, finding, policy)
	if errors.Is(err, gitops.ErrUnpatchable) {
		// Nothing here watches the GitOps file, so look again for a correction.
		return ctrl.Result{RequeueAfter: unpatchableRetryInterval}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// enrichFinding makes the LLM call for a Finding whose content needs enrichment, or decides not
// to, and records the outcome. stop reports that Reconcile should return res and err as they are;
// when it is false the Finding was enriched and Reconcile carries on.
func (r *FindingReconciler) enrichFinding(ctx context.Context, key types.NamespacedName, finding *candorv1alpha1.Finding, policy *candorv1alpha1.SignalPolicy) (res ctrl.Result, stop bool, err error) {
	log := logf.FromContext(ctx)

	// What the Finding's status says about this fingerprint, then what this process remembers.
	// Memory is ahead of the status when the read is stale or the last write did not land. In
	// both cases the remembered outcome is written again (a no-op if it is already there) and
	// the model is not called.
	var failure candorv1alpha1.EnrichmentFailure
	if f := finding.Status.EnrichmentFailure; f != nil && f.Fingerprint == finding.Status.Fingerprint {
		failure = *f
	}
	if memo, ok := r.loadEnrichMemo(key, finding); ok {
		if memo.settled {
			return ctrl.Result{}, true, r.writeEnrichOutcome(ctx, finding, memo)
		}
		if memo.failure.Attempts > failure.Attempts {
			if err := r.writeEnrichOutcome(ctx, finding, memo); err != nil {
				return ctrl.Result{}, true, err
			}
			failure = memo.failure
		} else {
			// The status holds at least what was remembered, so memory has done its job. Dropping
			// it here also means a record cleared from the status by hand stays cleared.
			r.enrichMemo.Delete(key)
		}
	}

	// Looked up first, since it also drops an entry left by earlier content.
	noAnswerWait := r.noAnswerWait(key, finding)
	_, waitingOnProvider := r.noAnswer.Load(key)

	// Retries stop at the total. They are also not spent on a Finding that has since been
	// resolved, whether the last call gave an unusable answer or none at all: nobody is waiting
	// on an analysis of it. The no-answer entry is kept, so a Finding that recurs is retried.
	retrying := failure.Attempts > 0 || waitingOnProvider
	if failure.Attempts >= maxEnrichAttemptsTotal || (retrying && finding.Status.VerificationOutcome == signal.VerificationResolved) {
		metrics.EnrichmentSkippedTotal.WithLabelValues("retries_exhausted").Inc()
		return ctrl.Result{}, true, nil
	}

	// Checked before the budget, so a Finding that is waiting for its next attempt does not spend
	// a budget unit on a call that is not going to be made.
	if failure.Attempts > 0 {
		retryAt := failure.LastAttemptTime.Add(enrichRetryDelay(failure.Attempts))
		if wait := retryAt.Sub(r.now()); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, true, nil
		}
	}

	// Also before the budget, and for the same reason: the provider gave no answer last time and
	// the wait before asking it again has not passed.
	if noAnswerWait > 0 {
		return ctrl.Result{RequeueAfter: noAnswerWait}, true, nil
	}

	budgetSpent := false
	if policy != nil {
		allowed, err := signal.CheckBudget(ctx, r.Client, policy)
		if err != nil {
			return ctrl.Result{}, true, err
		}
		if policy.Spec.Budget != nil {
			metrics.BudgetCallsLimit.WithLabelValues(policy.Namespace, policy.Name).Set(float64(policy.Spec.Budget.MaxCalls))
			metrics.BudgetCallsUsed.WithLabelValues(policy.Namespace, policy.Name).Set(float64(policy.Status.BudgetCallsUsed))
		}
		if !allowed {
			metrics.EnrichmentSkippedTotal.WithLabelValues("budget_exhausted").Inc()
			// Emitted every time budget blocks a call, not just on the first transition - the
			// Kubernetes Events API already coalesces repeated identical (object, reason)
			// events into one Event with an incrementing count, so this doesn't spam.
			r.Recorder.Eventf(policy, corev1.EventTypeWarning, "BudgetExhausted",
				"enrichment for %s/%s skipped - budget exhausted (%d/%d calls this window)",
				finding.Namespace, finding.Name, policy.Status.BudgetCallsUsed, policy.Spec.Budget.MaxCalls)
			held := ctrl.Result{}
			if retrying {
				// A retry was due and its own requeue has been used up, so schedule another look.
				// A first attempt held by the budget waits for the next event or resync, as it
				// always has.
				held.RequeueAfter = enrichBudgetRecheck
			}
			return held, true, r.markEnrichPending(ctx, finding, failure)
		}
		budgetSpent = policy.Spec.Budget != nil
	}

	resp, err := r.LLM.Enrich(ctx, llm.Request{
		Provider:   finding.Spec.Source.Provider,
		Severity:   finding.Spec.Severity,
		Summary:    finding.Spec.Summary,
		Kind:       finding.Spec.Source.Kind,
		Name:       finding.Spec.Source.Name,
		FixedImage: finding.Spec.FixedImage,
	})
	// A backend reports usage on a failed call too when it got far enough to know it, so the
	// token metric does not undercount exactly when calls are going wrong.
	metrics.RecordLLMTokens(resp.Usage.Provider, resp.Usage.InputTokens, resp.Usage.OutputTokens)

	memo := enrichMemo{uid: finding.UID, fingerprint: finding.Status.Fingerprint}
	if err != nil {
		if detail := llm.Detail(err); detail != nil {
			log.Error(err, "LLM enrichment failed", "detail", detail.Error())
		} else {
			log.Error(err, "LLM enrichment failed")
		}
		if !llm.IsUnusableAnswer(err) {
			// No answer came back. The Finding is tried again after a wait that grows with each
			// call in a row that gets none, and never gives up, so a rate limit, an outage or a
			// bad key heals on its own. No error is returned, because the retry is scheduled here
			// and must not also go through controller-runtime's backoff, and nothing is written
			// to the Finding, because a status write would trigger an immediate reconcile.
			//
			// The budget unit counted for the call is given back only when the backend is sure
			// the call cost nothing: the budget is for calls that cost something, and an outage
			// must not use it up. When the backend cannot tell (a proxy's error page in place of
			// the provider's reply), the unit stays spent, so the budget still bounds calls that
			// may be billed without Candor seeing an answer.
			metrics.LLMCallsTotal.WithLabelValues("error").Inc()
			if budgetSpent && llm.IsNotBilled(err) {
				if refundErr := signal.RefundBudget(ctx, r.Client, policy); refundErr != nil {
					log.Error(refundErr, "could not give back the budget unit for a call that got no answer")
				} else {
					metrics.BudgetCallsUsed.WithLabelValues(policy.Namespace, policy.Name).Set(float64(policy.Status.BudgetCallsUsed))
				}
			}
			return ctrl.Result{RequeueAfter: r.recordNoAnswer(key, finding)}, true, nil
		}
		r.noAnswer.Delete(key)
		metrics.LLMCallsTotal.WithLabelValues("invalid").Inc()
		return r.recordEnrichFailure(ctx, key, finding, memo, failure, err)
	}
	r.noAnswer.Delete(key)

	hypotheses, truncated := toHypotheses(resp.Hypotheses)
	if truncated {
		log.Info("cut an LLM hypothesis's cause or rationale to the size limit",
			"causeLimitBytes", llm.MaxCauseBytes, "rationaleLimitBytes", llm.MaxRationaleBytes)
	}
	if len(hypotheses) < len(resp.Hypotheses) {
		log.Info("kept fewer LLM hypotheses than returned: over the cap, confidence outside [0, 1], or an invalid first entry",
			"returned", len(resp.Hypotheses), "kept", len(hypotheses), "cap", llm.MaxHypotheses)
	}

	// An answer with nothing kept was billed like any other, and is retried within the same limit
	// as an unusable one: with a small model the usual cause is one bad value in the first entry,
	// and the next answer is often fine (issue #211). It keeps its own result label so it can be
	// told apart from an answer that could not be parsed.
	if len(hypotheses) == 0 {
		metrics.LLMCallsTotal.WithLabelValues("empty").Inc()
		return r.recordEnrichFailure(ctx, key, finding, memo, failure,
			fmt.Errorf("the model returned %d hypotheses and none was usable", len(resp.Hypotheses)))
	}

	memo.settled = true
	memo.hypotheses = hypotheses
	memo.condition = metav1.Condition{
		Type:    conditionEnriched,
		Status:  metav1.ConditionTrue,
		Reason:  reasonEnriched,
		Message: fmt.Sprintf("The model returned %d usable hypotheses.", len(hypotheses)),
	}
	metrics.LLMCallsTotal.WithLabelValues("success").Inc()

	// Remembered before the write: if the write fails, the next reconcile writes the same answer
	// again from memory, and the model is not called a second time for it.
	r.enrichMemo.Store(key, memo)
	if err := r.writeEnrichOutcome(ctx, finding, memo); err != nil {
		return ctrl.Result{}, true, err
	}
	// The write returns the Finding as it now is. If its content changed during the call, the
	// hypotheses just stored are for content it no longer has, and must not drive a pull request:
	// stop here, and the reconcile that the content change triggers enriches the new content.
	if signal.NeedsEnrichment(finding) {
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{}, false, nil
}

// recordEnrichFailure counts one more unusable answer for finding's current content, stores it on
// the Finding and schedules the next attempt, if there is one. cause is what was wrong with the
// answer. The returned values are enrichFinding's.
func (r *FindingReconciler) recordEnrichFailure(ctx context.Context, key types.NamespacedName, finding *candorv1alpha1.Finding, memo enrichMemo, failure candorv1alpha1.EnrichmentFailure, cause error) (ctrl.Result, bool, error) {
	memo.failure = candorv1alpha1.EnrichmentFailure{
		Fingerprint:     memo.fingerprint,
		Attempts:        failure.Attempts + 1,
		LastAttemptTime: metav1.NewTime(r.now()),
	}
	memo.condition = metav1.Condition{
		Type:    conditionEnriched,
		Status:  metav1.ConditionFalse,
		Reason:  reasonEnrichmentError,
		Message: enrichFailureMessage(memo.failure, cause),
	}
	exhausted := memo.failure.Attempts >= maxEnrichAttemptsTotal
	switch {
	case exhausted:
		memo.condition.Reason = reasonRetriesExhausted
	case memo.failure.Attempts >= maxEnrichAttempts:
		memo.condition.Reason = reasonRetryingDaily
	}
	// Remembered before the write, so the count holds even if the write fails.
	r.enrichMemo.Store(key, memo)
	if err := r.writeEnrichOutcome(ctx, finding, memo); err != nil {
		return ctrl.Result{}, true, err
	}
	if exhausted {
		r.Recorder.Eventf(finding, corev1.EventTypeWarning, "EnrichmentRetriesExhausted", "%s", memo.condition.Message)
		return ctrl.Result{}, true, nil
	}
	// No error is returned: the retry is scheduled here and must not also go through
	// controller-runtime's own backoff.
	return ctrl.Result{RequeueAfter: enrichRetryDelay(memo.failure.Attempts)}, true, nil
}

// noAnswerWait is how much longer to wait before calling the provider again for finding's
// current content, after a call that got no answer. Zero means a call may be made.
func (r *FindingReconciler) noAnswerWait(key types.NamespacedName, finding *candorv1alpha1.Finding) time.Duration {
	v, ok := r.noAnswer.Load(key)
	if !ok {
		return 0
	}
	entry := v.(noAnswerBackoff)
	if entry.uid != finding.UID || entry.fingerprint != finding.Status.Fingerprint {
		r.noAnswer.Delete(key)
		return 0
	}
	return max(entry.notBefore.Sub(r.now()), 0)
}

// recordNoAnswer notes one more call in a row that got no answer for finding's current content,
// and returns how long to wait before the next.
func (r *FindingReconciler) recordNoAnswer(key types.NamespacedName, finding *candorv1alpha1.Finding) time.Duration {
	entry := noAnswerBackoff{uid: finding.UID, fingerprint: finding.Status.Fingerprint}
	if v, ok := r.noAnswer.Load(key); ok {
		if prev := v.(noAnswerBackoff); prev.uid == entry.uid && prev.fingerprint == entry.fingerprint {
			entry.failures = prev.failures
		}
	}
	entry.failures++
	delay := noAnswerRetryMax
	// The shift is bounded so it cannot overflow however long the outage lasts.
	if doublings := entry.failures - 1; doublings < 16 {
		delay = min(noAnswerRetryBase<<doublings, noAnswerRetryMax)
	}
	entry.notBefore = r.now().Add(delay)
	r.noAnswer.Store(key, entry)
	return delay
}

// enrichFailureMessage is the Enriched condition's message after an unusable answer. It gives the
// next attempt as a time, not a delay, so it still reads correctly hours after it was written.
func enrichFailureMessage(failure candorv1alpha1.EnrichmentFailure, enrichErr error) string {
	next := "No further attempt is made until the content changes."
	if failure.Attempts < maxEnrichAttemptsTotal {
		next = fmt.Sprintf("The next attempt is not before %s, or when the content changes.",
			failure.LastAttemptTime.Add(enrichRetryDelay(failure.Attempts)).UTC().Format(time.RFC3339))
	}
	return truncateText(fmt.Sprintf("Enrichment call %d of at most %d for this content gave no usable answer. %s %s",
		failure.Attempts, maxEnrichAttemptsTotal, next, enrichErr), maxConditionMessageBytes)
}

// loadEnrichMemo returns what this process remembers about enriching finding's current content.
// A memo for another Finding of the same name (deleted and recreated) or for content the Finding
// no longer has is discarded.
func (r *FindingReconciler) loadEnrichMemo(key types.NamespacedName, finding *candorv1alpha1.Finding) (enrichMemo, bool) {
	v, ok := r.enrichMemo.Load(key)
	if !ok {
		return enrichMemo{}, false
	}
	memo := v.(enrichMemo)
	if memo.uid != finding.UID || memo.fingerprint != finding.Status.Fingerprint {
		r.enrichMemo.Delete(key)
		return enrichMemo{}, false
	}
	return memo, true
}

// writeEnrichOutcome writes a remembered enrichment outcome to finding's status. It is a patch,
// not an update: an update fails with a conflict if anything else touched the Finding during the
// LLM call, and the outcome of a call that was paid for would be lost and bought again. Writing
// an outcome that is already stored changes nothing.
func (r *FindingReconciler) writeEnrichOutcome(ctx context.Context, finding *candorv1alpha1.Finding, memo enrichMemo) error {
	base := finding.DeepCopy()
	memo.apply(finding)
	return r.Status().Patch(ctx, finding, client.MergeFrom(base))
}

// markEnrichPending sets the Enriched condition to Pending when it still describes an attempt on
// content the Finding no longer has. Called only when a call is being held back: writing it just
// before a call would trigger an immediate reconcile, and so a second call, if that call failed.
func (r *FindingReconciler) markEnrichPending(ctx context.Context, finding *candorv1alpha1.Finding, failure candorv1alpha1.EnrichmentFailure) error {
	c := meta.FindStatusCondition(finding.Status.Conditions, conditionEnriched)
	if c == nil || c.Reason == reasonPending || failure.Attempts > 0 {
		return nil
	}
	base := finding.DeepCopy()
	meta.SetStatusCondition(&finding.Status.Conditions, metav1.Condition{
		Type:               conditionEnriched,
		Status:             metav1.ConditionUnknown,
		Reason:             reasonPending,
		Message:            "The Finding's content changed since the last enrichment attempt, and the new content has not been sent to the model yet.",
		ObservedGeneration: finding.Generation,
	})
	return r.Status().Patch(ctx, finding, client.MergeFrom(base))
}

// pullRequestPolicy returns the policy whose GitOpsRepo a pull request for finding may use. For a
// webhook Finding that is the policy that authenticated the delivery, not providerPolicy, the first
// in the namespace that enables the provider: a sender holding one policy's secret must not reach
// another policy's repository. nil if that policy is gone or no longer accepts webhook signals.
func (r *FindingReconciler) pullRequestPolicy(ctx context.Context, finding *candorv1alpha1.Finding, providerPolicy *candorv1alpha1.SignalPolicy) (*candorv1alpha1.SignalPolicy, error) {
	if finding.Spec.Source.Provider != webhook.ProviderName {
		return providerPolicy, nil
	}
	name := webhook.PolicyName(finding.Spec.Source)
	if name == "" {
		return nil, nil
	}
	policy := &candorv1alpha1.SignalPolicy{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: finding.Namespace, Name: name}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting SignalPolicy %s/%s: %w", finding.Namespace, name, err)
	}
	if policy.Spec.WebhookReceiver == nil || !slices.Contains(policy.Spec.Providers, webhook.ProviderName) {
		return nil, nil
	}
	return policy, nil
}

// tryProposePullRequest attempts ProposePullRequest for finding's top hypothesis. It is a no-op -
// silently degrading to Notify, which internal/signal.Ingest already queued for this Finding onto
// notify's shared async pool (best-effort - it may still be in flight, or dropped if that pool was
// saturated, not a guaranteed-delivered fact) - whenever any precondition isn't met: GitOps or
// ComputeFix isn't wired up, policy has no GitOpsRepo, the top
// hypothesis didn't recommend it, this exact fingerprint was already attempted, the OperatingPolicy
// panic switch is in Audit mode (docs/design.md:189, checked first and before either budget is
// touched, so it's a genuine full stop), no concrete fix can be mechanically derived
// (ComputeFix), the per-namespace pull request budget is exhausted, or the
// cluster-wide OperatingPolicy rate limit is exhausted (checked in addition to and after the
// per-namespace one).
//
// Two distinct kinds of "didn't happen" are deliberately handled differently, mirroring how
// NeedsEnrichment/EnrichedFingerprint already treat the LLM path:
//   - "no mechanical fix exists for this content" is a deterministic property of the Finding's
//     current fingerprint - it marks ProposedPullRequestFingerprint so it isn't recomputed on
//     every resync, the same "no repeat work for unchanged content" rule EnrichedFingerprint
//     already enforces for LLM calls.
//   - Pull request budget exhaustion and a real error opening the pull request are both
//     transient, policy-level or infrastructure conditions unrelated to this Finding's content -
//     neither marks the fingerprint, so a later reconcile (a resync, or controller-runtime's own
//     backoff after a returned error) gets a genuine second chance once the condition clears.
//
// Only a real error opening the pull request (or reading its prerequisites) is returned from this
// function, so the reconcile retries with controller-runtime's own backoff.
func (r *FindingReconciler) tryProposePullRequest(ctx context.Context, finding *candorv1alpha1.Finding, policy *candorv1alpha1.SignalPolicy) error {
	log := logf.FromContext(ctx)

	// An unset ImageRepository is "not configured" too, not "no fix": marking every Finding's
	// fingerprint here would keep them from a pull request once it is set.
	if r.GitOps == nil || r.ComputeFix == nil || policy == nil || policy.Spec.GitOpsRepo == nil ||
		policy.Spec.GitOpsRepo.ImageRepository == "" {
		return nil
	}
	if len(finding.Status.Hypotheses) == 0 || finding.Status.Hypotheses[0].RecommendedAction != candorv1alpha1.ActionProposePullRequest {
		return nil
	}
	if finding.Status.ProposedPullRequestFingerprint == finding.Status.Fingerprint {
		return nil
	}
	// A resolved Finding keeps its fixed image and hypotheses, and an attempt that was held back
	// would otherwise go ahead for an issue that is gone. Not marked, so it is attempted if the
	// issue comes back.
	if finding.Status.VerificationOutcome == signal.VerificationResolved {
		return nil
	}

	// Checked before anything else, including before computing a fix or touching either budget:
	// the panic switch (docs/design.md:189) is meant to be a genuine, immediate full stop, not
	// "still counted against a namespace's budget but not executed". A namespace's own allowance
	// is untouched while Audit mode is active.
	operatingPolicy, err := signal.FindOperatingPolicy(ctx, r.Client)
	if err != nil {
		return fmt.Errorf("finding OperatingPolicy: %w", err)
	}
	if signal.InAuditMode(operatingPolicy) {
		metrics.PullRequestsTotal.WithLabelValues("audit_mode").Inc()
		r.Recorder.Eventf(operatingPolicy, corev1.EventTypeWarning, "AuditModeActive",
			"ProposePullRequest for %s/%s skipped - OperatingPolicy is in Audit mode", finding.Namespace, finding.Name)
		return nil
	}

	fix, ok, err := r.ComputeFix(ctx, r.Client, finding, policy.Spec.GitOpsRepo)
	// Neither of these marks the fingerprint: the first settles by itself, the second may be a
	// mistake in the policy, and correcting it must bring the pull request back. The watch on
	// SignalPolicy does that, so there is no need to look again on a timer.
	if errors.Is(err, gitops.ErrStaleFinding) {
		return nil
	}
	if errors.Is(err, gitops.ErrOtherRepository) {
		log.Info("no pull request: "+err.Error(), "finding", finding.Name)
		r.Recorder.Eventf(finding, corev1.EventTypeWarning, "FixedImageRepositoryMismatch", "no pull request: %s", err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("computing fix for Finding %s/%s: %w", finding.Namespace, finding.Name, err)
	}
	if ok && !fix.Valid() {
		logf.FromContext(ctx).Info("no fix: the fix is not a valid image tag bump",
			"repository", fix.Repository, "newTag", fix.NewTag)
		ok = false
	}
	if !ok {
		metrics.PullRequestsTotal.WithLabelValues("no_mechanical_fix").Inc()
		return r.markPullRequestFingerprintAttempted(ctx, finding)
	}

	// Read and validate the Secret before either budget below is touched. Both budgets persist
	// their spend the moment they say "allowed", not on actual success - a misconfigured Secret
	// (missing, wrong key) fails identically on every retry, and reordering this ahead of them
	// means that failure keeps surfacing as a visible error instead of silently exhausting a
	// namespace's or the cluster's entire pull request allowance (as low as 1/24h) on an attempt
	// that could never have succeeded regardless of budget.
	secretKey := client.ObjectKey{Namespace: policy.Namespace, Name: policy.Spec.GitOpsRepo.SecretRef.Name}
	tokenBytes, err := signal.ResolveSecretKey(ctx, r.Client, secretKey, "token")
	if err != nil {
		return fmt.Errorf("resolving GitOpsRepo secret: %w", err)
	}
	token := string(tokenBytes)

	// Called by Open right before its first write, so neither budget is charged when the file needs
	// no pull request, when one is already open, or when an earlier attempt already paid.
	spend := func(ctx context.Context) (bool, error) {
		allowed, err := signal.CheckPullRequestBudget(ctx, r.Client, policy)
		if err != nil {
			return false, fmt.Errorf("checking pull request budget for SignalPolicy %s/%s: %w", policy.Namespace, policy.Name, err)
		}
		if !allowed {
			metrics.PullRequestsTotal.WithLabelValues("budget_exhausted").Inc()
			r.Recorder.Eventf(policy, corev1.EventTypeWarning, "PullRequestBudgetExhausted",
				"ProposePullRequest for %s/%s skipped - pull request budget exhausted (%d/%d this window)",
				finding.Namespace, finding.Name, policy.Status.PullRequestsOpened, signal.MaxPullRequests(policy))
			return false, nil
		}

		// Checked in addition to, and after, the per-namespace budget above: a namespace can sit
		// comfortably under its own cap while the cluster-wide ceiling is exhausted by everyone else
		// combined (docs/design.md:189's "one noisy provider cannot exhaust the whole cluster's
		// allowance"). Both must allow before a pull request opens.
		globalAllowed, err := signal.CheckGlobalPullRequestBudget(ctx, r.Client, operatingPolicy)
		if err != nil {
			return false, errors.Join(fmt.Errorf("checking global pull request budget: %w", err),
				signal.RefundPullRequestBudget(ctx, r.Client, policy))
		}
		if !globalAllowed {
			metrics.PullRequestsTotal.WithLabelValues("global_budget_exhausted").Inc()
			r.Recorder.Eventf(operatingPolicy, corev1.EventTypeWarning, "GlobalPullRequestBudgetExhausted",
				"ProposePullRequest for %s/%s skipped - cluster-wide pull request budget exhausted",
				finding.Namespace, finding.Name)
			return false, signal.RefundPullRequestBudget(ctx, r.Client, policy)
		}
		return true, nil
	}

	prURL, created, err := r.GitOps.Open(ctx, token, policy.Spec.GitOpsRepo, fix, finding, spend)
	switch {
	case errors.Is(err, gitops.ErrNotAllowed):
		return nil
	case errors.Is(err, gitops.ErrNothingToPropose):
		log.Info("no pull request: "+err.Error(), "finding", finding.Name)
		metrics.PullRequestsTotal.WithLabelValues("no_mechanical_fix").Inc()
		return r.markPullRequestFingerprintAttempted(ctx, finding)
	case errors.Is(err, gitops.ErrUnpatchable):
		metrics.PullRequestsTotal.WithLabelValues("error").Inc()
		log.Info("no pull request: "+err.Error(), "finding", finding.Name)
		r.Recorder.Eventf(policy, corev1.EventTypeWarning, "GitOpsFileUnpatchable", "no pull request for %s: %s", finding.Name, err)
		return err
	case err != nil:
		metrics.PullRequestsTotal.WithLabelValues("error").Inc()
		log.Error(err, "opening pull request", "finding", finding.Name)
		return fmt.Errorf("opening pull request for Finding %s/%s: %w", finding.Namespace, finding.Name, err)
	}
	if created {
		metrics.PullRequestsTotal.WithLabelValues("success").Inc()
	} else {
		metrics.PullRequestsTotal.WithLabelValues("already_open").Inc()
	}

	finding.Status.ProposedPullRequestURL = prURL
	if err := r.markPullRequestFingerprintAttempted(ctx, finding); err != nil {
		return err
	}
	r.Recorder.Eventf(finding, corev1.EventTypeNormal, "PullRequestProposed", "pull request %s", prURL)

	return nil
}

// markPullRequestFingerprintAttempted records that ProposePullRequest has been decided (one way or
// another, not necessarily successfully) for finding's current fingerprint. Also persists
// ProposedPullRequestURL when the caller already set it in memory (the success path) - a single
// Status().Update() covers both fields.
func (r *FindingReconciler) markPullRequestFingerprintAttempted(ctx context.Context, finding *candorv1alpha1.Finding) error {
	finding.Status.ProposedPullRequestFingerprint = finding.Status.Fingerprint
	if err := r.Status().Update(ctx, finding); err != nil {
		return fmt.Errorf("recording pull request attempt on Finding %s/%s: %w", finding.Namespace, finding.Name, err)
	}
	return nil
}

// toHypotheses converts llm.Hypothesis (Confidence as a 0.0-1.0 float64, fine for an in-process
// API response type) to the CRD's Hypothesis (Confidence as a 0-100 int32 - Kubernetes API
// convention discourages floats in CRD schemas; see the field's doc comment), for every backend.
//
// Like sanitizeRecommendedAction, it holds a backend's confidence values and count to what the CRD
// accepts, so one bad value cannot get the whole status update rejected and requeued, paying for the same bad
// answer on every retry. An entry with confidence outside [0, 1] is dropped rather than clamped (a
// clamp would turn a malformed answer into a confident one), and at most llm.MaxHypotheses are
// kept. Cause and Rationale are cut to llm.MaxCauseBytes and llm.MaxRationaleBytes for the same
// reason: an oversized object fails the status update too. That limit is enforced here only, the
// CRD schema has no maxLength for either field. The second return value reports whether any text
// was cut. The exception is the first entry: tryProposePullRequest decides from Hypotheses[0] alone,
// so if the model's own first choice is invalid nothing is kept, rather than promoting a
// lower-ranked entry into the deciding slot.
func toHypotheses(in []llm.Hypothesis) ([]candorv1alpha1.Hypothesis, bool) {
	out := make([]candorv1alpha1.Hypothesis, 0, llm.MaxHypotheses)
	truncated := false
	if len(in) > 0 && !validConfidence(in[0].Confidence) {
		return out, truncated
	}
	for _, h := range in {
		if len(out) == llm.MaxHypotheses {
			break
		}
		if !validConfidence(h.Confidence) {
			continue
		}
		if len(h.Cause) > llm.MaxCauseBytes || len(h.Rationale) > llm.MaxRationaleBytes {
			truncated = true
		}
		out = append(out, candorv1alpha1.Hypothesis{
			Cause:             truncateText(h.Cause, llm.MaxCauseBytes),
			Confidence:        int32(math.Round(h.Confidence * 100)),
			Rationale:         truncateText(h.Rationale, llm.MaxRationaleBytes),
			RecommendedAction: sanitizeRecommendedAction(h.RecommendedAction),
		})
	}
	return out, truncated
}

// truncatedSuffix marks text that truncateText cut, so a reader can tell it from a complete answer.
const truncatedSuffix = "..."

// truncateText returns s cut to at most maxBytes bytes, suffix included, without splitting a
// UTF-8 character. Text already within the limit is returned unchanged. A limit too small to hold
// the suffix gets the cut text with no suffix.
func truncateText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	suffix := truncatedSuffix
	if maxBytes < len(suffix) {
		suffix = ""
	}
	cut := max(maxBytes-len(suffix), 0)
	// A character is at most utf8.UTFMax bytes, so a cut inside one is at most UTFMax-1 bytes past
	// its start. Backing off no further than that keeps text that is not valid UTF-8 from being
	// discarded wholesale.
	for back := 0; back < utf8.UTFMax-1 && cut > 0 && !utf8.RuneStart(s[cut]); back++ {
		cut--
	}
	return s[:cut] + suffix
}

// validConfidence also rejects NaN, which fails both comparisons.
func validConfidence(c float64) bool {
	return c >= 0 && c <= 1
}

// sanitizeRecommendedAction validates an LLM's recommended action against Candor's fixed catalog,
// independent of which backend produced it. This is real defense in depth, not redundant with the
// CRD's own `+kubebuilder:validation:Enum` on Hypothesis.RecommendedAction: without this, an
// out-of-catalog value would make the API server reject the *whole* status update, not just drop
// the bad field, blocking every valid hypothesis alongside it and causing an endless reconcile
// retry against a backend that keeps producing the same bad value. Anthropic's own structured
// outputs make this unreachable in practice today, but a less-constrained backend (docs/design.md's
// deferred fine-tuned-model note: "the independent validation... stays necessary regardless - this
// was one model, one test, defense in depth, not proof it holds for every model") could reach it.
func sanitizeRecommendedAction(action string) string {
	switch action {
	case "", candorv1alpha1.ActionNotify, candorv1alpha1.ActionProposePullRequest:
		return action
	default:
		return ""
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *FindingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		// GetEventRecorderFor is deprecated in favour of GetEventRecorder (the events.k8s.io/v1
		// API), but controller-runtime's own internal.go still calls it internally with the same
		// suppression - the old client-go record.EventRecorder is what every reference
		// controller in the ecosystem still uses, and migrating buys nothing right now against a
		// "not yet removed" warning. Worth revisiting if it's ever actually scheduled for
		// removal.
		r.Recorder = mgr.GetEventRecorderFor("candor") //nolint:staticcheck
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&candorv1alpha1.Finding{}).
		Watches(&candorv1alpha1.Suppression{}, handler.EnqueueRequestsFromMapFunc(r.findingsForSuppression)).
		// Only for a changed spec: this controller writes each budget it charges to the policy's status.
		Watches(&candorv1alpha1.SignalPolicy{}, handler.EnqueueRequestsFromMapFunc(r.findingsForPolicy),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("finding").
		Complete(r)
}

// findingsForSuppression maps a Suppression event (create/update/delete) to the Findings in its
// namespace whose current fingerprint it mutes - the watch that makes suppression apply and lift
// promptly, rather than only on the next unrelated Finding event.
func (r *FindingReconciler) findingsForSuppression(ctx context.Context, obj client.Object) []reconcile.Request {
	suppression, ok := obj.(*candorv1alpha1.Suppression)
	if !ok {
		return nil
	}

	findings := &candorv1alpha1.FindingList{}
	if err := r.List(ctx, findings, client.InNamespace(suppression.Namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "listing Findings for Suppression watch", "suppression", suppression.Name)
		return nil
	}

	var requests []reconcile.Request
	for i := range findings.Items {
		f := &findings.Items[i]
		if f.Status.Fingerprint == suppression.Spec.Fingerprint {
			requests = append(requests, reconcile.Request{
				Namespace: f.Namespace, Name: f.Name,
			})
		}
	}
	return requests
}

// findingsForPolicy maps a SignalPolicy event to the Findings in its namespace that still want a pull
// request, so that correcting gitOpsRepo opens it without waiting for the next Finding event.
func (r *FindingReconciler) findingsForPolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	findings := &candorv1alpha1.FindingList{}
	if err := r.List(ctx, findings, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "listing Findings for SignalPolicy watch", "policy", obj.GetName())
		return nil
	}

	var requests []reconcile.Request
	for i := range findings.Items {
		f := &findings.Items[i]
		if len(f.Status.Hypotheses) == 0 || f.Status.Hypotheses[0].RecommendedAction != candorv1alpha1.ActionProposePullRequest ||
			f.Status.ProposedPullRequestFingerprint == f.Status.Fingerprint {
			continue
		}
		requests = append(requests, reconcile.Request{Namespace: f.Namespace, Name: f.Name})
	}
	return requests
}
