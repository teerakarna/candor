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
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
	"github.com/teerakarna/candor/internal/llm"
	"github.com/teerakarna/candor/internal/metrics"
	"github.com/teerakarna/candor/internal/signal"
)

// unusableAnswer is a fake backend whose model answers, and is billed, but the answer cannot be
// used. This is the failure that counts against the retry limit.
func unusableAnswer() *countingLLM {
	return &countingLLM{
		resp: llm.Response{Usage: llm.Usage{Provider: "retry-test", InputTokens: 100, OutputTokens: 20}},
		err:  llm.Unusable(errors.New("simulated malformed answer")),
	}
}

// retryHarness is a FindingReconciler over a fake client, with a clock the test moves by hand.
type retryHarness struct {
	t        *testing.T
	c        client.Client
	r        *FindingReconciler
	llm      *countingLLM
	recorder *record.FakeRecorder
	now      time.Time
	key      ctrl.Request
}

func newRetryHarness(t *testing.T, fakeLLM *countingLLM, objs ...client.Object) *retryHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := candorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	finding := newTestFinding("f1")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objs, finding)...).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()
	h := &retryHarness{
		t: t, c: c, llm: fakeLLM, recorder: record.NewFakeRecorder(100),
		now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		key: ctrl.Request{NamespacedName: namespacedName(finding)},
	}
	h.r = &FindingReconciler{Client: c, Scheme: scheme, LLM: fakeLLM, Recorder: h.recorder, Now: func() time.Time { return h.now }}
	return h
}

func (h *retryHarness) reconcile() ctrl.Result {
	h.t.Helper()
	res, err := h.r.Reconcile(context.Background(), h.key)
	if err != nil {
		h.t.Fatalf("Reconcile returned an error: %v", err)
	}
	return res
}

func (h *retryHarness) finding() *candorv1alpha1.Finding {
	h.t.Helper()
	got := &candorv1alpha1.Finding{}
	if err := h.c.Get(context.Background(), h.key.NamespacedName, got); err != nil {
		h.t.Fatal(err)
	}
	return got
}

func (h *retryHarness) wantCalls(want int32) {
	h.t.Helper()
	if got := h.llm.calls.Load(); got != want {
		h.t.Fatalf("LLM calls = %d, want %d", got, want)
	}
}

func (h *retryHarness) wantCondition(status metav1.ConditionStatus, reason string) {
	h.t.Helper()
	cond := meta.FindStatusCondition(h.finding().Status.Conditions, conditionEnriched)
	if cond == nil {
		h.t.Fatalf("no %s condition", conditionEnriched)
	}
	if cond.Status != status || cond.Reason != reason {
		h.t.Fatalf("condition = %s/%s, want %s/%s (message %q)", cond.Status, cond.Reason, status, reason, cond.Message)
	}
}

// The core of #172: an unusable answer is retried a fixed number of times, with the delays
// honoured even when the Finding is reconciled again straight away, and after that once a day.
func TestFindingReconciler_UnusableAnswer_RetriesAreBoundedAndDelayed(t *testing.T) {
	h := newRetryHarness(t, unusableAnswer())
	invalidBefore := testutil.ToFloat64(metrics.LLMCallsTotal.WithLabelValues("invalid"))

	// First failure: counted, scheduled, and reported as no error so controller-runtime's own
	// backoff does not also retry it.
	if res := h.reconcile(); res.RequeueAfter != enrichRetryDelays[0] {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, enrichRetryDelays[0])
	}
	h.wantCalls(1)
	h.wantCondition(metav1.ConditionFalse, reasonEnrichmentError)
	if f := h.finding().Status.EnrichmentFailure; f == nil || f.Attempts != 1 || f.Fingerprint != testFingerprint1 {
		t.Fatalf("EnrichmentFailure = %+v, want 1 attempt for %s", f, testFingerprint1)
	}
	if got := h.finding().Status.EnrichedFingerprint; got != "" {
		t.Fatalf("EnrichedFingerprint = %q, want empty after a failed call", got)
	}

	// The status write above triggers an immediate reconcile in a real cluster. It must wait.
	if res := h.reconcile(); res.RequeueAfter != enrichRetryDelays[0] {
		t.Fatalf("early reconcile RequeueAfter = %v, want the full %v", res.RequeueAfter, enrichRetryDelays[0])
	}
	h.now = h.now.Add(enrichRetryDelays[0] - time.Second)
	if res := h.reconcile(); res.RequeueAfter != time.Second {
		t.Fatalf("RequeueAfter one second early = %v, want 1s", res.RequeueAfter)
	}
	h.wantCalls(1)

	// Second failure, after the first delay.
	h.now = h.now.Add(time.Second)
	if res := h.reconcile(); res.RequeueAfter != enrichRetryDelays[1] {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, enrichRetryDelays[1])
	}
	h.wantCalls(2)

	// Third failure is the last quick one: the next is a day away, and the condition says so.
	h.now = h.now.Add(enrichRetryDelays[1])
	if res := h.reconcile(); res.RequeueAfter != enrichCooldown {
		t.Fatalf("RequeueAfter = %v, want %v once the quick retries are used up", res.RequeueAfter, enrichCooldown)
	}
	h.wantCalls(maxEnrichAttempts)
	h.wantCondition(metav1.ConditionFalse, reasonRetryingDaily)

	// During the day's wait, however often it is reconciled, no call is made.
	h.now = h.now.Add(enrichCooldown - time.Minute)
	for range 5 {
		if res := h.reconcile(); res.RequeueAfter != time.Minute {
			t.Fatalf("RequeueAfter = %v during the wait, want 1m", res.RequeueAfter)
		}
	}
	h.wantCalls(maxEnrichAttempts)
	if got := testutil.ToFloat64(metrics.LLMCallsTotal.WithLabelValues("invalid")) - invalidBefore; got != maxEnrichAttempts {
		t.Errorf("candor_llm_calls_total{result=invalid} increased by %v, want %d", got, maxEnrichAttempts)
	}

	// After the wait there is one more call, and then another day's wait. If the cause has been
	// fixed in the meantime, that call succeeds and the Finding recovers on its own.
	h.now = h.now.Add(time.Minute)
	if res := h.reconcile(); res.RequeueAfter != enrichCooldown {
		t.Fatalf("RequeueAfter = %v after the daily attempt failed, want %v", res.RequeueAfter, enrichCooldown)
	}
	h.wantCalls(maxEnrichAttempts + 1)
	h.wantCondition(metav1.ConditionFalse, reasonRetryingDaily)
	h.reconcile()
	h.wantCalls(maxEnrichAttempts + 1)
}

// What the daily attempt is for: the cause was the environment, it has been fixed, and the Finding
// recovers without anyone resetting it.
func TestFindingReconciler_UnusableAnswer_RecoversAfterCooldown(t *testing.T) {
	fakeLLM := unusableAnswer()
	h := newRetryHarness(t, fakeLLM)
	for i := range maxEnrichAttempts {
		h.reconcile()
		if i < len(enrichRetryDelays) {
			h.now = h.now.Add(enrichRetryDelays[i])
		}
	}
	h.wantCalls(maxEnrichAttempts)
	h.wantCondition(metav1.ConditionFalse, reasonRetryingDaily)

	fakeLLM.err = nil
	fakeLLM.resp = llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}
	h.now = h.now.Add(enrichCooldown)
	h.reconcile()

	h.wantCalls(maxEnrichAttempts + 1)
	h.wantCondition(metav1.ConditionTrue, reasonEnriched)
	if got := h.finding().Status.EnrichmentFailure; got != nil {
		t.Errorf("EnrichmentFailure = %+v, want nil after recovery", got)
	}
}

// A call that never got an answer was not billed and must keep retrying, or one provider outage
// would leave every Finding it touched unenriched for good.
func TestFindingReconciler_NoAnswer_IsNotCountedAndKeepsRetrying(t *testing.T) {
	h := newRetryHarness(t, &countingLLM{err: errors.New("simulated 503")})
	// More calls than the limit on unusable answers, and enough to reach the longest wait.
	const calls = maxEnrichAttemptsTotal + 5
	want := noAnswerRetryBase
	for i := range calls {
		res := h.reconcile()
		if res.RequeueAfter != want {
			t.Fatalf("call %d: RequeueAfter = %v, want %v", i+1, res.RequeueAfter, want)
		}
		h.wantCalls(int32(i + 1))

		// A reconcile before the wait is over (a resync, an unrelated event) makes no call.
		h.now = h.now.Add(want - time.Second)
		if res := h.reconcile(); res.RequeueAfter != time.Second {
			t.Fatalf("call %d: RequeueAfter = %v one second before the wait ends, want 1s", i+1, res.RequeueAfter)
		}
		h.wantCalls(int32(i + 1))
		h.now = h.now.Add(time.Second)
		want = min(want*2, noAnswerRetryMax)
	}
	if want != noAnswerRetryMax {
		t.Fatalf("the test did not reach the longest wait, got to %v", want)
	}
	got := h.finding()
	if got.Status.EnrichmentFailure != nil {
		t.Errorf("EnrichmentFailure = %+v, want nil: nothing was billed", got.Status.EnrichmentFailure)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, conditionEnriched); c != nil {
		t.Errorf("condition = %+v, want none: a status write would trigger an immediate reconcile", c)
	}
}

// When the provider is back, the first answer ends the waits, and a later outage starts them
// again from the base.
func TestFindingReconciler_NoAnswer_WaitStartsAgainAfterAnAnswer(t *testing.T) {
	fakeLLM := &countingLLM{err: errors.New("simulated 503")}
	h := newRetryHarness(t, fakeLLM)
	h.reconcile()
	h.now = h.now.Add(noAnswerRetryBase)
	if res := h.reconcile(); res.RequeueAfter != 2*noAnswerRetryBase {
		t.Fatalf("RequeueAfter = %v after the second call with no answer, want %v", res.RequeueAfter, 2*noAnswerRetryBase)
	}

	h.now = h.now.Add(2 * noAnswerRetryBase)
	fakeLLM.err = llm.Unusable(errors.New("simulated malformed answer"))
	h.reconcile()
	h.wantCalls(3)

	h.now = h.now.Add(enrichRetryDelays[0])
	fakeLLM.err = errors.New("simulated 503")
	if res := h.reconcile(); res.RequeueAfter != noAnswerRetryBase {
		t.Fatalf("RequeueAfter = %v for the first call with no answer after an answer, want %v", res.RequeueAfter, noAnswerRetryBase)
	}
	h.wantCalls(4)
}

// #200: a call the provider turned down does not use up the budget, however many there are.
func TestFindingReconciler_NoAnswer_DoesNotSpendBudget(t *testing.T) {
	policy := testPolicy(2)
	fakeLLM := &countingLLM{err: llm.NotBilled(errors.New("simulated 503 from the provider"))}
	h := newRetryHarness(t, fakeLLM, policy)
	used := func() int32 {
		got := &candorv1alpha1.SignalPolicy{}
		if err := h.c.Get(context.Background(), client.ObjectKeyFromObject(policy), got); err != nil {
			t.Fatal(err)
		}
		return got.Status.BudgetCallsUsed
	}

	gauge := metrics.BudgetCallsUsed.WithLabelValues(policy.Namespace, policy.Name)

	wait := noAnswerRetryBase
	for i := range 6 {
		h.reconcile()
		h.wantCalls(int32(i + 1))
		if got := used(); got != 0 {
			t.Fatalf("BudgetCallsUsed = %d after %d calls with no answer, want 0", got, i+1)
		}
		if got := testutil.ToFloat64(gauge); got != 0 {
			t.Fatalf("budget_calls_used gauge = %v after a refund, want 0", got)
		}
		h.now = h.now.Add(wait)
		wait = min(wait*2, noAnswerRetryMax)
	}
	select {
	case e := <-h.recorder.Events:
		t.Fatalf("event %q emitted, want none: the budget was never exhausted", e)
	default:
	}

	// The provider is back: the call that is answered is the one that counts.
	fakeLLM.err = nil
	fakeLLM.resp = llm.Response{Hypotheses: []llm.Hypothesis{{Cause: "c", Confidence: 0.9, Rationale: "r"}}}
	h.reconcile()
	h.wantCalls(7)
	h.wantCondition(metav1.ConditionTrue, reasonEnriched)
	if got := used(); got != 1 {
		t.Fatalf("BudgetCallsUsed = %d after the answered call, want 1", got)
	}
}

// The other half of #200: when the backend cannot tell whether a call was billed (a proxy's error
// page in place of the provider's reply), the unit stays spent, so the budget still bounds it.
func TestFindingReconciler_NoAnswer_OfUnknownCostKeepsItsBudgetUnit(t *testing.T) {
	policy := testPolicy(2)
	h := newRetryHarness(t, &countingLLM{err: errors.New("simulated 504 page from a proxy")}, policy)
	used := func() int32 {
		got := &candorv1alpha1.SignalPolicy{}
		if err := h.c.Get(context.Background(), client.ObjectKeyFromObject(policy), got); err != nil {
			t.Fatal(err)
		}
		return got.Status.BudgetCallsUsed
	}

	h.reconcile()
	h.now = h.now.Add(noAnswerRetryBase)
	h.reconcile()
	h.wantCalls(2)
	if got := used(); got != 2 {
		t.Fatalf("BudgetCallsUsed = %d after two calls of unknown cost, want 2", got)
	}

	// The budget is spent, so the third call is not made.
	h.now = h.now.Add(2 * noAnswerRetryBase)
	h.reconcile()
	h.wantCalls(2)
	if got := h.finding().Status.EnrichmentFailure; got != nil {
		t.Errorf("EnrichmentFailure = %+v, want nil: no answer was seen, so no attempt is counted", got)
	}
}

// A Finding whose calls get no answer keeps its budget unit when the cost is unknown. When that
// spends the budget, the Finding is looked at again, not left until the next resync.
func TestFindingReconciler_NoAnswer_HeldByBudgetIsRescheduled(t *testing.T) {
	h := newRetryHarness(t, &countingLLM{err: errors.New("simulated 401")}, testPolicy(1))
	h.reconcile()
	h.now = h.now.Add(noAnswerRetryBase)

	if res := h.reconcile(); res.RequeueAfter != enrichBudgetRecheck {
		t.Fatalf("RequeueAfter = %v with the call held by budget, want %v", res.RequeueAfter, enrichBudgetRecheck)
	}
	h.wantCalls(1)
}

func TestFindingReconciler_UnusableAnswer_NewFingerprintStartsAgain(t *testing.T) {
	h := newRetryHarness(t, unusableAnswer())
	for i := range maxEnrichAttempts {
		h.reconcile()
		if i < len(enrichRetryDelays) {
			h.now = h.now.Add(enrichRetryDelays[i])
		}
	}
	h.wantCalls(maxEnrichAttempts)

	f := h.finding()
	f.Status.Fingerprint = testFingerprint2
	if err := h.c.Status().Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.wantCalls(maxEnrichAttempts + 1)
	if got := h.finding().Status.EnrichmentFailure; got == nil || got.Attempts != 1 || got.Fingerprint != testFingerprint2 {
		t.Fatalf("EnrichmentFailure = %+v, want 1 attempt for the new fingerprint", got)
	}
}

func TestFindingReconciler_EnrichSucceedsAfterFailure_ClearsTheRecord(t *testing.T) {
	fakeLLM := unusableAnswer()
	h := newRetryHarness(t, fakeLLM)
	h.reconcile()

	fakeLLM.err = nil
	fakeLLM.resp = llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}
	h.now = h.now.Add(enrichRetryDelays[0])
	h.reconcile()

	h.wantCalls(2)
	h.wantCondition(metav1.ConditionTrue, reasonEnriched)
	got := h.finding()
	if got.Status.EnrichmentFailure != nil {
		t.Errorf("EnrichmentFailure = %+v, want nil after a successful call", got.Status.EnrichmentFailure)
	}
	if got.Status.EnrichedFingerprint != testFingerprint1 || len(got.Status.Hypotheses) != 1 {
		t.Errorf("status = %+v, want enriched with one hypothesis", got.Status)
	}
}

// A Finding that is waiting for its next attempt must not use up budget.
func TestFindingReconciler_UnusableAnswer_WaitingDoesNotSpendBudget(t *testing.T) {
	policy := testPolicy(10)
	h := newRetryHarness(t, unusableAnswer(), policy)
	used := func() int32 {
		got := &candorv1alpha1.SignalPolicy{}
		if err := h.c.Get(context.Background(), client.ObjectKeyFromObject(policy), got); err != nil {
			t.Fatal(err)
		}
		return got.Status.BudgetCallsUsed
	}

	h.reconcile()
	if got := used(); got != 1 {
		t.Fatalf("BudgetCallsUsed = %d after one call, want 1", got)
	}
	for range 5 {
		h.reconcile()
	}
	if got := used(); got != 1 {
		t.Fatalf("BudgetCallsUsed = %d after reconciles that made no call, want 1", got)
	}
}

// #173 and #211: an answer with nothing usable is not reported as a success, and is retried within
// the same limit as an answer that could not be parsed.
func TestFindingReconciler_NoUsableHypotheses_IsVisibleAndRetried(t *testing.T) {
	// The first entry's confidence is out of range, so toHypotheses keeps nothing.
	fakeLLM := &countingLLM{resp: llm.Response{Hypotheses: []llm.Hypothesis{
		{Cause: "x", Confidence: 90, Rationale: "r"},
	}}}
	h := newRetryHarness(t, fakeLLM)
	beforeEmpty := testutil.ToFloat64(metrics.LLMCallsTotal.WithLabelValues("empty"))
	beforeSuccess := testutil.ToFloat64(metrics.LLMCallsTotal.WithLabelValues("success"))

	if res := h.reconcile(); res.RequeueAfter != enrichRetryDelays[0] {
		t.Fatalf("RequeueAfter = %v after the first empty answer, want %v", res.RequeueAfter, enrichRetryDelays[0])
	}
	h.reconcile()

	h.wantCalls(1)
	h.wantCondition(metav1.ConditionFalse, reasonEnrichmentError)
	got := h.finding()
	if got.Status.EnrichedFingerprint != "" {
		t.Errorf("EnrichedFingerprint = %q, want empty: the content has no enrichment yet", got.Status.EnrichedFingerprint)
	}
	if got.Status.EnrichmentFailure == nil || got.Status.EnrichmentFailure.Attempts != 1 {
		t.Errorf("EnrichmentFailure = %+v, want 1 attempt", got.Status.EnrichmentFailure)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionEnriched)
	if !strings.Contains(cond.Message, "returned 1 hypotheses and none was usable") {
		t.Errorf("condition message = %q, want it to say what was wrong with the answer", cond.Message)
	}
	if got := testutil.ToFloat64(metrics.LLMCallsTotal.WithLabelValues("empty")) - beforeEmpty; got != 1 {
		t.Errorf("candor_llm_calls_total{result=empty} increased by %v, want 1", got)
	}
	if got := testutil.ToFloat64(metrics.LLMCallsTotal.WithLabelValues("success")) - beforeSuccess; got != 0 {
		t.Errorf("candor_llm_calls_total{result=success} increased by %v, want 0", got)
	}

	// The next answer is fine, which is what a small model usually does.
	h.now = h.now.Add(enrichRetryDelays[0])
	fakeLLM.resp = llm.Response{Hypotheses: []llm.Hypothesis{{Cause: "c", Confidence: 0.9, Rationale: "r"}}}
	h.reconcile()
	h.wantCalls(2)
	h.wantCondition(metav1.ConditionTrue, reasonEnriched)
	if got := h.finding().Status.EnrichmentFailure; got != nil {
		t.Errorf("EnrichmentFailure = %+v after a usable answer, want nil", got)
	}
}

// #211: a model that never returns anything usable is not asked for ever.
func TestFindingReconciler_NoUsableHypotheses_TotalIsCapped(t *testing.T) {
	h := newRetryHarness(t, &countingLLM{resp: llm.Response{}})
	for i := range maxEnrichAttemptsTotal {
		h.reconcile()
		h.wantCalls(int32(i + 1))
		h.now = h.now.Add(enrichCooldown)
	}
	h.wantCondition(metav1.ConditionFalse, reasonRetriesExhausted)
	h.reconcile()
	h.wantCalls(maxEnrichAttemptsTotal)
}

// The second half of #172: a call that fails after the model answered is still billed.
func TestFindingReconciler_UnusableAnswer_CountsReportedTokens(t *testing.T) {
	const provider = "retry-token-test"
	in := metrics.LLMTokensTotal.WithLabelValues(provider, metrics.DirectionInput)
	out := metrics.LLMTokensTotal.WithLabelValues(provider, metrics.DirectionOutput)
	inBefore, outBefore := testutil.ToFloat64(in), testutil.ToFloat64(out)

	h := newRetryHarness(t, &countingLLM{
		resp: llm.Response{Usage: llm.Usage{Provider: provider, InputTokens: 120, OutputTokens: 30}},
		err:  llm.Unusable(errors.New("simulated truncated answer")),
	})
	h.reconcile()

	if got := testutil.ToFloat64(in) - inBefore; got != 120 {
		t.Errorf("input tokens increased by %v, want 120", got)
	}
	if got := testutil.ToFloat64(out) - outBefore; got != 30 {
		t.Errorf("output tokens increased by %v, want 30", got)
	}
}

// Something else writes to the Finding while the model is being called. The failure must still be
// counted: losing it would mean an immediate second billed call with no delay.
func TestFindingReconciler_UnusableAnswer_CountedDespiteConcurrentWrite(t *testing.T) {
	fakeLLM := unusableAnswer()
	h := newRetryHarness(t, fakeLLM)
	fakeLLM.onCall = func() {
		f := h.finding()
		f.Status.VerificationOutcome = signal.VerificationResolved
		if err := h.c.Status().Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
	}

	h.reconcile()
	h.reconcile()

	h.wantCalls(1)
	got := h.finding()
	if got.Status.EnrichmentFailure == nil || got.Status.EnrichmentFailure.Attempts != 1 {
		t.Errorf("EnrichmentFailure = %+v, want 1 attempt", got.Status.EnrichmentFailure)
	}
	if got.Status.VerificationOutcome != signal.VerificationResolved {
		t.Errorf("VerificationOutcome = %q, want the concurrent write kept", got.Status.VerificationOutcome)
	}
}

// The same for a successful call: the answer that was paid for is stored, not discarded.
func TestFindingReconciler_Success_StoredDespiteConcurrentWrite(t *testing.T) {
	fakeLLM := &countingLLM{resp: llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}}
	h := newRetryHarness(t, fakeLLM)
	fakeLLM.onCall = func() {
		f := h.finding()
		f.Status.VerificationOutcome = signal.VerificationResolved
		if err := h.c.Status().Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
	}

	h.reconcile()
	h.reconcile()

	h.wantCalls(1)
	got := h.finding()
	if got.Status.EnrichedFingerprint != testFingerprint1 || len(got.Status.Hypotheses) != 1 {
		t.Errorf("status = %+v, want the hypotheses stored", got.Status)
	}
	if got.Status.VerificationOutcome != signal.VerificationResolved {
		t.Errorf("VerificationOutcome = %q, want the concurrent write kept", got.Status.VerificationOutcome)
	}
}

// The reconciler reads the Finding from a cache that can lag its own status write, and an old CRD
// drops the new status field altogether. Either way the limit must still hold.
func TestFindingReconciler_UnusableAnswer_LimitHoldsWhenStatusIsNotVisible(t *testing.T) {
	h := newRetryHarness(t, unusableAnswer())
	for range maxEnrichAttemptsTotal + 5 {
		h.reconcile()
		// A second reconcile straight away must wait, although the status no longer says why.
		// Then undo what the reconciler stored, as a stale read or a pruned field would.
		f := h.finding()
		f.Status.EnrichmentFailure = nil
		if err := h.c.Status().Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
		h.reconcile()
		f = h.finding()
		f.Status.EnrichmentFailure = nil
		if err := h.c.Status().Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
		h.now = h.now.Add(enrichCooldown)
	}
	h.wantCalls(maxEnrichAttemptsTotal)
}

func TestFindingReconciler_Success_NotRepeatedWhenStatusIsNotVisible(t *testing.T) {
	h := newRetryHarness(t, &countingLLM{resp: llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}})
	h.reconcile()

	f := h.finding()
	f.Status.EnrichedFingerprint = ""
	if err := h.c.Status().Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.wantCalls(1)
}

// The condition must not go on describing content the Finding no longer has.
func TestFindingReconciler_ContentChange_MarksConditionPending(t *testing.T) {
	policy := testPolicy(1)
	h := newRetryHarness(t, &countingLLM{resp: llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}}, policy)
	h.reconcile()
	h.wantCondition(metav1.ConditionTrue, reasonEnriched)

	// New content arrives, and the one-call budget is already spent, so no call is made.
	f := h.finding()
	f.Status.Fingerprint = testFingerprint2
	if err := h.c.Status().Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	h.reconcile()

	h.wantCalls(1)
	h.wantCondition(metav1.ConditionUnknown, reasonPending)
}

// The write that stores a good answer fails. The answer must not be lost, and must not be bought
// again: the next reconcile stores it from memory.
func TestFindingReconciler_Success_FailedWriteIsRepeatedWithoutASecondCall(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := candorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	finding := newTestFinding("f1")
	failWrites := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(finding).
		WithStatusSubresource(&candorv1alpha1.Finding{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if failWrites {
					return errors.New("simulated API server error")
				}
				return cl.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	fakeLLM := &countingLLM{resp: llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: fakeLLM, Recorder: record.NewFakeRecorder(10)}
	key := ctrl.Request{NamespacedName: namespacedName(finding)}
	ctx := context.Background()

	if _, err := r.Reconcile(ctx, key); err == nil {
		t.Fatal("want the write error returned so the reconcile is retried")
	}
	failWrites = false
	if _, err := r.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}

	if got := fakeLLM.calls.Load(); got != 1 {
		t.Fatalf("LLM calls = %d, want 1", got)
	}
	got := &candorv1alpha1.Finding{}
	if err := c.Get(ctx, key.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.EnrichedFingerprint != testFingerprint1 || len(got.Status.Hypotheses) != 1 {
		t.Errorf("status = %+v, want the answer stored on the second reconcile", got.Status)
	}
}

// The Finding's content changes while the model is answering for the old content. The answer is
// kept, but Reconcile must stop there and not go on to propose a pull request from it.
func TestFindingReconciler_ContentChangedDuringCall_StopsBeforePullRequest(t *testing.T) {
	fakeLLM := &countingLLM{resp: llm.Response{Hypotheses: []llm.Hypothesis{{Cause: testCauseOutdatedImage, Confidence: 0.8, Rationale: "r"}}}}
	h := newRetryHarness(t, fakeLLM)
	fakeLLM.onCall = func() {
		f := h.finding()
		f.Status.Fingerprint = testFingerprint2
		if err := h.c.Status().Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
	}

	_, stop, err := h.r.enrichFinding(context.Background(), h.key.NamespacedName, h.finding(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !stop {
		t.Fatal("stop = false, want true: the stored hypotheses are for content the Finding no longer has")
	}
	got := h.finding()
	if got.Status.Fingerprint != testFingerprint2 || got.Status.EnrichedFingerprint != testFingerprint1 {
		t.Errorf("Fingerprint = %q, EnrichedFingerprint = %q, want fp-2 and fp-1", got.Status.Fingerprint, got.Status.EnrichedFingerprint)
	}

	// The new content is then enriched in its own right.
	fakeLLM.onCall = nil
	h.reconcile()
	h.wantCalls(2)
	if got := h.finding().Status.EnrichedFingerprint; got != testFingerprint2 {
		t.Errorf("EnrichedFingerprint = %q, want %q", got, testFingerprint2)
	}
}

// A Finding deleted and recreated under the same name is a new Finding, and gets its own attempts.
func TestFindingReconciler_RecreatedFinding_DoesNotInheritTheLimit(t *testing.T) {
	h := newRetryHarness(t, unusableAnswer())
	for i := range maxEnrichAttempts {
		h.reconcile()
		if i < len(enrichRetryDelays) {
			h.now = h.now.Add(enrichRetryDelays[i])
		}
	}
	h.wantCalls(maxEnrichAttempts)

	ctx := context.Background()
	if err := h.c.Delete(ctx, h.finding()); err != nil {
		t.Fatal(err)
	}
	recreated := newTestFinding("f1")
	recreated.UID = "a-different-uid"
	if err := h.c.Create(ctx, recreated); err != nil {
		t.Fatal(err)
	}
	recreated.Status.Fingerprint = testFingerprint1
	if err := h.c.Status().Update(ctx, recreated); err != nil {
		t.Fatal(err)
	}

	h.reconcile()
	h.wantCalls(maxEnrichAttempts + 1)
}

// failUntilCooldown drives h through the quick attempts, leaving it at the start of the daily ones.
func failUntilCooldown(h *retryHarness) {
	h.t.Helper()
	for i := range maxEnrichAttempts {
		h.reconcile()
		if i < len(enrichRetryDelays) {
			h.now = h.now.Add(enrichRetryDelays[i])
		}
	}
	h.wantCalls(maxEnrichAttempts)
}

// The daily attempts are bounded too: content that can never be enriched is paid for a fixed
// number of times in total, not once a day for ever.
func TestFindingReconciler_UnusableAnswer_TotalIsCapped(t *testing.T) {
	h := newRetryHarness(t, unusableAnswer())
	failUntilCooldown(h)
	for range 30 {
		h.now = h.now.Add(enrichCooldown)
		h.reconcile()
	}
	h.wantCalls(maxEnrichAttemptsTotal)
	skippedBefore := testutil.ToFloat64(metrics.EnrichmentSkippedTotal.WithLabelValues("retries_exhausted"))
	if res := h.reconcile(); res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v once the total is reached, want 0", res.RequeueAfter)
	}
	if got := testutil.ToFloat64(metrics.EnrichmentSkippedTotal.WithLabelValues("retries_exhausted")) - skippedBefore; got != 1 {
		t.Errorf("candor_enrichment_skipped_total{reason=retries_exhausted} increased by %v, want 1", got)
	}
	h.wantCondition(metav1.ConditionFalse, reasonRetriesExhausted)
	cond := meta.FindStatusCondition(h.finding().Status.Conditions, conditionEnriched)
	if !strings.Contains(cond.Message, "No further attempt") {
		t.Errorf("condition message = %q, want it to say no further attempt is made", cond.Message)
	}
	// One Event, when the last attempt is used, not one per failure along the way.
	if got := len(h.recorder.Events); got != 1 {
		t.Fatalf("%d events, want 1", got)
	}
	if event := <-h.recorder.Events; !strings.Contains(event, "EnrichmentRetriesExhausted") {
		t.Errorf("event = %q, want EnrichmentRetriesExhausted", event)
	}
}

// A retry is not spent on a Finding that has since been resolved, however few attempts it has had.
func TestFindingReconciler_UnusableAnswer_NoRetryOnceResolved(t *testing.T) {
	h := newRetryHarness(t, unusableAnswer())
	h.reconcile()

	f := h.finding()
	f.Status.VerificationOutcome = signal.VerificationResolved
	if err := h.c.Status().Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(3 * enrichCooldown)
	if res := h.reconcile(); res.RequeueAfter != 0 {
		t.Errorf("RequeueAfter = %v for a resolved Finding, want 0", res.RequeueAfter)
	}
	h.wantCalls(1)
}

// The same after a call that got no answer: it is neither made again nor rescheduled, and does
// not take budget from live Findings at each new window. A Finding that recurs is retried.
func TestFindingReconciler_NoAnswer_NoRetryOnceResolved(t *testing.T) {
	policy := testPolicy(3)
	h := newRetryHarness(t, &countingLLM{err: errors.New("simulated 504 page from a proxy")}, policy)
	h.reconcile()
	setOutcome := func(outcome string) {
		t.Helper()
		f := h.finding()
		f.Status.VerificationOutcome = outcome
		if err := h.c.Status().Update(context.Background(), f); err != nil {
			t.Fatal(err)
		}
	}

	setOutcome(signal.VerificationResolved)
	for range 3 {
		h.now = h.now.Add(noAnswerRetryMax)
		if res := h.reconcile(); res.RequeueAfter != 0 {
			t.Fatalf("RequeueAfter = %v for a resolved Finding, want 0", res.RequeueAfter)
		}
	}
	h.wantCalls(1)

	setOutcome(signal.VerificationRecurred)
	h.reconcile()
	h.wantCalls(2)
}

// A retry that comes due while the budget is spent is looked at again, not dropped.
func TestFindingReconciler_UnusableAnswer_RetryHeldByBudgetIsRescheduled(t *testing.T) {
	policy := testPolicy(1)
	h := newRetryHarness(t, unusableAnswer(), policy)
	h.reconcile() // uses the one budget unit and fails
	h.now = h.now.Add(enrichRetryDelays[0])

	if res := h.reconcile(); res.RequeueAfter != enrichBudgetRecheck {
		t.Fatalf("RequeueAfter = %v with the retry held by budget, want %v", res.RequeueAfter, enrichBudgetRecheck)
	}
	h.wantCalls(1)
}
