package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
	"github.com/teerakarna/candor/internal/gitops"
	"github.com/teerakarna/candor/internal/llm"
	"github.com/teerakarna/candor/internal/provider/trivy"
	"github.com/teerakarna/candor/internal/provider/webhook"
	"github.com/teerakarna/candor/internal/signal"
)

const (
	testSecretName          = "github-token"
	testPRURL               = "https://github.com/acme/gitops/pull/1"
	testOperatingPolicyName = "default"
)

// fakeOpener is a fake gitops.Opener that records whether it was called - enough to prove the
// reconciler's decision of whether to open a pull request at all, without making a real GitHub
// call (internal/gitops/github_test.go already covers what GitHubOpener itself sends).
type fakeOpener struct {
	calls atomic.Int32
	url   string
	err   error
	repo  *candorv1alpha1.GitOpsRepo
	fix   gitops.Fix
}

func (f *fakeOpener) Open(ctx context.Context, token string, repo *candorv1alpha1.GitOpsRepo, fix gitops.Fix, finding *candorv1alpha1.Finding, spend gitops.Spend) (string, bool, error) {
	if allowed, err := spend(ctx); err != nil || !allowed {
		return "", false, cmp.Or(err, gitops.ErrNotAllowed)
	}
	f.calls.Add(1)
	f.repo, f.fix = repo, fix
	return f.url, true, f.err
}

func pullRequestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := candorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(trivy.GroupVersionKind, &unstructured.Unstructured{})
	listGVK := trivy.GroupVersionKind
	listGVK.Kind += "List"
	scheme.AddKnownTypeWithName(listGVK, &unstructured.UnstructuredList{})
	return scheme
}

// vulnReportWithFix builds a VulnerabilityReport unstructured object whose vulnerabilities all
// agree on fixedVersion - the case that used to produce a fix from Trivy (issue #216). fixFromReport
// reads it.
func vulnReportWithFix() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(trivy.GroupVersionKind)
	u.SetName("vr-1")
	u.SetNamespace(corev1.NamespaceDefault)
	_ = unstructured.SetNestedField(u.Object, testImageRepository, "report", "artifact", "repository")
	_ = unstructured.SetNestedField(u.Object, "v1.0.0", "report", "artifact", "tag")
	_ = unstructured.SetNestedSlice(u.Object, []any{
		map[string]any{"fixedVersion": testFixedTag},
	}, "report", "vulnerabilities")
	return u
}

const (
	testImageRepository = "ghcr.io/foo/bar"
	testFixedTag        = "v1.2.0"
)

// fixFromReport stands in for a source that names a fixed image (issue #223), so the tests can
// reach the pull request path: it returns a fix when the Finding's report exists, and none when
// it does not.
func fixFromReport(ctx context.Context, c client.Client, finding *candorv1alpha1.Finding, _ *candorv1alpha1.GitOpsRepo) (gitops.Fix, bool, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(trivy.GroupVersionKind)
	if err := c.Get(ctx, client.ObjectKey{Namespace: finding.Namespace, Name: finding.Spec.Source.RefName}, u); err != nil {
		return gitops.Fix{}, false, client.IgnoreNotFound(err)
	}
	return gitops.Fix{Repository: testImageRepository, CurrentTag: "v1.0.0", NewTag: testFixedTag}, true, nil
}

func gitOpsPolicy(maxPullRequests int32) *candorv1alpha1.SignalPolicy {
	return &candorv1alpha1.SignalPolicy{
		Name: testPolicyName, Namespace: corev1.NamespaceDefault,
		Spec: candorv1alpha1.SignalPolicySpec{
			Providers: []string{testProvider},
			GitOpsRepo: &candorv1alpha1.GitOpsRepo{
				Owner: "acme", Repo: "gitops", Path: "values.yaml", YAMLPath: "image.tag",
				ImageRepository: testImageRepository,
				SecretRef:       corev1.LocalObjectReference{Name: testSecretName},
			},
			PullRequestBudget: &candorv1alpha1.PullRequestBudget{MaxPullRequests: maxPullRequests, WindowSeconds: 86400},
		},
	}
}

// permissiveOperatingPolicy has plenty of global headroom - used by every test where the global
// brake isn't what's under test, so CheckGlobalPullRequestBudget's fail-closed default (no
// OperatingPolicy) doesn't mask what the test actually wants to prove.
func permissiveOperatingPolicy() *candorv1alpha1.OperatingPolicy {
	return &candorv1alpha1.OperatingPolicy{
		Name: testOperatingPolicyName,
		Spec: candorv1alpha1.OperatingPolicySpec{
			PullRequestRateLimit: &candorv1alpha1.PullRequestRateLimit{MaxPullRequests: 100, WindowSeconds: 86400},
		},
	}
}

func gitHubTokenSecret() *corev1.Secret {
	return &corev1.Secret{
		Name: testSecretName, Namespace: corev1.NamespaceDefault,
		Data: map[string][]byte{"token": []byte("test-token")},
	}
}

// findingRecommending builds a Finding already past enrichment (EnrichedFingerprint matches
// Fingerprint, so Reconcile's enrichment gate is a no-op and only tryProposePullRequest's own
// logic is under test) with recommendedAction already set on its top hypothesis.
func findingRecommending(refName, action string) *candorv1alpha1.Finding {
	return &candorv1alpha1.Finding{
		Name: "f1", Namespace: corev1.NamespaceDefault,
		Spec: candorv1alpha1.FindingSpec{
			Source: candorv1alpha1.FindingSource{
				Provider: testProvider, Kind: testKind, Name: testResourceName,
				RefKind: testRefKindVulnReport, RefName: refName,
			},
			Severity: "CRITICAL",
			Summary:  "3 critical vulns",
		},
		Status: candorv1alpha1.FindingStatus{
			Fingerprint:         testFingerprint1,
			EnrichedFingerprint: testFingerprint1,
			Hypotheses: []candorv1alpha1.Hypothesis{
				{Cause: testCauseOutdatedImage, Confidence: 80, Rationale: "fix available", RecommendedAction: action},
			},
		},
	}
}

func TestFindingReconciler_ProposePullRequest_OpensPR(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	recorder := record.NewFakeRecorder(10)
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: recorder}

	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}

	if got := opener.calls.Load(); got != 1 {
		t.Fatalf("Opener calls = %d, want 1", got)
	}

	got := &candorv1alpha1.Finding{}
	if err := c.Get(ctx, namespacedName(finding), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ProposedPullRequestURL != opener.url {
		t.Errorf("ProposedPullRequestURL = %q, want %q", got.Status.ProposedPullRequestURL, opener.url)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "PullRequestProposed") {
			t.Errorf("event = %q, want it to mention PullRequestProposed", event)
		}
	default:
		t.Fatal("expected a PullRequestProposed event, got none")
	}
}

func TestFindingReconciler_ProposePullRequest_NotRecommended_OpenerNeverCalled(t *testing.T) {
	scheme := pullRequestScheme(t)
	// A fix is mechanically computable (vulnReportWithFix exists), but the top hypothesis
	// recommends Notify - the reconciler must never override that with its own judgement.
	finding := findingRecommending("vr-1", candorv1alpha1.ActionNotify)
	policy := gitOpsPolicy(1)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: record.NewFakeRecorder(10)}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 (top hypothesis recommended Notify)", got)
	}
}

func TestFindingReconciler_ProposePullRequest_NoMechanicalFix_OpenerNeverCalled(t *testing.T) {
	scheme := pullRequestScheme(t)
	// RecommendedAction says ProposePullRequest, but the referenced VulnerabilityReport doesn't
	// exist at all - ComputeFix must independently refuse regardless of the model's opinion.
	finding := findingRecommending("does-not-exist", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: record.NewFakeRecorder(10)}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 (no mechanical fix computable)", got)
	}

	got := &candorv1alpha1.Finding{}
	if err := c.Get(context.Background(), namespacedName(finding), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ProposedPullRequestURL != "" {
		t.Errorf("ProposedPullRequestURL = %q, want empty", got.Status.ProposedPullRequestURL)
	}
}

func TestFindingReconciler_ProposePullRequest_BudgetExhausted_SkipsAndEmitsEvent(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(0) // already exhausted
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	recorder := record.NewFakeRecorder(10)
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: recorder}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 (pull request budget exhausted)", got)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "PullRequestBudgetExhausted") {
			t.Errorf("event = %q, want it to mention PullRequestBudgetExhausted", event)
		}
	default:
		t.Fatal("expected a PullRequestBudgetExhausted event, got none")
	}
}

// TestFindingReconciler_ProposePullRequest_NoMechanicalFix_DoesNotRetryOnResync proves the
// ProposedPullRequestFingerprint gate actually holds across repeated reconciles of unchanged
// content (a periodic resync, not just a single call) - the same volume-regression shape
// docs/design.md requires for a brake, applied to the "no fix exists" verdict rather than a
// numeric ceiling: N reconciles must compute the fix exactly once, not once per reconcile.
func TestFindingReconciler_ProposePullRequest_NoMechanicalFix_DoesNotRetryOnResync(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("does-not-exist", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: record.NewFakeRecorder(10)}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: namespacedName(finding)}
	const n = 5
	for i := range n {
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 across %d reconciles of the same unfixable content", got, n)
	}
}

// TestFindingReconciler_ProposePullRequest_ErrorOpeningRetriesOnNextReconcile proves the opposite
// of the fingerprint gate above: a real error opening the pull request must NOT be treated as
// "decided" for this fingerprint, or a transient GitHub outage would permanently give up on an
// otherwise-fixable Finding.
func TestFindingReconciler_ProposePullRequest_ErrorOpeningRetriesOnNextReconcile(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(2)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{err: fmt.Errorf("simulated GitHub API outage")}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: record.NewFakeRecorder(10)}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: namespacedName(finding)}

	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("expected the opener's error to surface from Reconcile")
	}
	if got := opener.calls.Load(); got != 1 {
		t.Fatalf("Opener calls after first (failing) reconcile = %d, want 1", got)
	}

	opener.err = nil
	opener.url = "https://github.com/acme/gitops/pull/2"
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("retry reconcile: %v", err)
	}
	if got := opener.calls.Load(); got != 2 {
		t.Fatalf("Opener calls after the outage cleared = %d, want 2 (the fingerprint must still be retriable)", got)
	}
}

func TestFindingReconciler_ProposePullRequest_NoOpenerWired_NoOp(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()

	// GitOps deliberately left nil - matches a deployment where the capability isn't wired up.
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, Recorder: record.NewFakeRecorder(10)}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
}

// TestFindingReconciler_ProposePullRequest_AuditMode_IsAGenuineFullStop is the regression #40
// exists for: docs/design.md:189's panic switch must stop ProposePullRequest before either budget
// is even checked, not just before the pull request opens - otherwise flipping to Audit still
// quietly spends a namespace's (and the cluster's) allowance on attempts that never happen.
func TestFindingReconciler_ProposePullRequest_AuditMode_IsAGenuineFullStop(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(5)
	auditPolicy := permissiveOperatingPolicy()
	auditPolicy.Spec.Mode = candorv1alpha1.OperatingModeAudit

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix(), auditPolicy).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	recorder := record.NewFakeRecorder(10)
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: recorder}

	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 - Audit mode must block before opening anything", got)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "AuditModeActive") {
			t.Errorf("event = %q, want it to mention AuditModeActive", event)
		}
	default:
		t.Fatal("expected an AuditModeActive event, got none")
	}

	gotPolicy := &candorv1alpha1.SignalPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: corev1.NamespaceDefault, Name: testPolicyName}, gotPolicy); err != nil {
		t.Fatal(err)
	}
	if gotPolicy.Status.PullRequestsOpened != 0 {
		t.Errorf("namespace's PullRequestsOpened = %d, want 0 - Audit mode must not spend the per-namespace budget", gotPolicy.Status.PullRequestsOpened)
	}

	gotGlobal := &candorv1alpha1.OperatingPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Name: testOperatingPolicyName}, gotGlobal); err != nil {
		t.Fatal(err)
	}
	if gotGlobal.Status.PullRequestsOpened != 0 {
		t.Errorf("global PullRequestsOpened = %d, want 0 - Audit mode must not spend the global budget either", gotGlobal.Status.PullRequestsOpened)
	}
}

// TestFindingReconciler_ProposePullRequest_ActiveMode_ProceedsNormally proves Mode=Active (the
// default) doesn't itself block anything - only Audit does.
func TestFindingReconciler_ProposePullRequest_ActiveMode_ProceedsNormally(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	activePolicy := permissiveOperatingPolicy()
	activePolicy.Spec.Mode = candorv1alpha1.OperatingModeActive

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix(), activePolicy).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: record.NewFakeRecorder(10)}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 1 {
		t.Fatalf("Opener calls = %d, want 1 (Mode=Active must not block anything)", got)
	}
}

// TestFindingReconciler_ProposePullRequest_NoOperatingPolicyAtAll_DeniesGlobally proves
// internal/signal.CheckGlobalPullRequestBudget's fail-closed default holds end-to-end through the
// reconciler: everything else about this Finding would succeed, but with no OperatingPolicy
// object anywhere in the cluster, ProposePullRequest stays off.
func TestFindingReconciler_ProposePullRequest_NoOperatingPolicyAtAll_DeniesGlobally(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), vulnReportWithFix()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	recorder := record.NewFakeRecorder(10)
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: recorder}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 - ProposePullRequest must stay off cluster-wide until an OperatingPolicy exists", got)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GlobalPullRequestBudgetExhausted") {
			t.Errorf("event = %q, want it to mention GlobalPullRequestBudgetExhausted", event)
		}
	default:
		t.Fatal("expected a GlobalPullRequestBudgetExhausted event, got none")
	}
}

// TestFindingReconciler_ProposePullRequest_GlobalBudgetBlocksEvenWithNamespaceRoomToSpare is the
// regression #39 exists for: docs/design.md:189 requires "a global rate limit across all
// namespaces, so one noisy provider cannot exhaust the whole cluster's allowance." Two different
// namespaces, each with plenty of per-namespace budget, collectively exceed a small global
// ceiling - the second must be blocked by the global check even though its own namespace has
// room to spare.
func TestFindingReconciler_ProposePullRequest_GlobalBudgetBlocksEvenWithNamespaceRoomToSpare(t *testing.T) {
	scheme := pullRequestScheme(t)

	finding1 := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy1 := gitOpsPolicy(100) // plenty of per-namespace room

	const secondNamespace = "team-b"
	finding2 := findingRecommending("vr-2", candorv1alpha1.ActionProposePullRequest)
	finding2.Namespace = secondNamespace
	finding2.Name = "f2"
	policy2 := gitOpsPolicy(100)
	policy2.Namespace = secondNamespace
	secret2 := gitHubTokenSecret()
	secret2.Namespace = secondNamespace
	report2 := vulnReportWithFix()
	report2.SetName("vr-2")
	report2.SetNamespace(secondNamespace)

	// The whole point of this test: only one pull request fits in the global window, despite
	// both namespaces individually allowing up to 100.
	globalPolicy := permissiveOperatingPolicy()
	globalPolicy.Spec.PullRequestRateLimit.MaxPullRequests = 1

	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding1, policy1, gitHubTokenSecret(), vulnReportWithFix(),
			finding2, policy2, secret2, report2, globalPolicy).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	recorder := record.NewFakeRecorder(10)
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: recorder}

	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName(finding1)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 1 {
		t.Fatalf("after the first namespace's Finding: Opener calls = %d, want 1", got)
	}
	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "PullRequestProposed") {
			t.Fatalf("first reconcile event = %q, want it to mention PullRequestProposed", event)
		}
	default:
		t.Fatal("expected a PullRequestProposed event after the first reconcile, got none")
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName(finding2)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 1 {
		t.Fatalf("after the second namespace's Finding: Opener calls = %d, want still 1 (global ceiling of 1 already spent by the first namespace)", got)
	}

	select {
	case event := <-recorder.Events:
		if !strings.Contains(event, "GlobalPullRequestBudgetExhausted") {
			t.Errorf("event = %q, want it to mention GlobalPullRequestBudgetExhausted", event)
		}
	default:
		t.Fatal("expected a GlobalPullRequestBudgetExhausted event, got none")
	}

	// No pull request opened, so the second namespace gets its own budget back.
	gotPolicy2 := &candorv1alpha1.SignalPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: secondNamespace, Name: testPolicyName}, gotPolicy2); err != nil {
		t.Fatal(err)
	}
	if gotPolicy2.Status.PullRequestsOpened != 0 {
		t.Errorf("second namespace's PullRequestsOpened = %d, want 0", gotPolicy2.Status.PullRequestsOpened)
	}
}

// TestFindingReconciler_ProposePullRequest_MissingSecret_NeverConsumesBudget is the regression for
// a misconfigured (here, entirely missing) GitOpsRepo Secret: this fails identically on every
// retry, so it must never touch either budget - checking the Secret before either one is exactly
// what stops a typo'd Secret from silently exhausting a namespace's (or the cluster's) entire pull
// request allowance, as low as 1/24h by default, without a single pull request ever opening.
func TestFindingReconciler_ProposePullRequest_MissingSecret_NeverConsumesBudget(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	policy := gitOpsPolicy(1)
	globalPolicy := permissiveOperatingPolicy()

	// gitHubTokenSecret() deliberately omitted - the misconfiguration under test.
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, vulnReportWithFix(), globalPolicy).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: record.NewFakeRecorder(10)}

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: namespacedName(finding)}

	// Retried 3 times, matching what controller-runtime's own backoff would actually do against a
	// persistent error - the whole point is that this must not behave differently on retry N than
	// on retry 1.
	for i := range 3 {
		if _, err := r.Reconcile(ctx, req); err == nil {
			t.Fatalf("reconcile %d: expected an error (Secret missing), got nil", i)
		}
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0 - a missing Secret must never reach GitOps.Open", got)
	}

	gotPolicy := &candorv1alpha1.SignalPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: corev1.NamespaceDefault, Name: testPolicyName}, gotPolicy); err != nil {
		t.Fatal(err)
	}
	if gotPolicy.Status.PullRequestsOpened != 0 {
		t.Errorf("namespace's PullRequestsOpened = %d, want 0 across 3 retries of a persistent Secret error", gotPolicy.Status.PullRequestsOpened)
	}

	gotGlobal := &candorv1alpha1.OperatingPolicy{}
	if err := c.Get(ctx, client.ObjectKey{Name: testOperatingPolicyName}, gotGlobal); err != nil {
		t.Fatal(err)
	}
	if gotGlobal.Status.PullRequestsOpened != 0 {
		t.Errorf("global PullRequestsOpened = %d, want 0 across 3 retries of a persistent Secret error", gotGlobal.Status.PullRequestsOpened)
	}
}

// Issue #216: a report whose vulnerabilities all agree on a fixed version used to become a pull
// request setting that package version as the image tag. With no fix source wired, none is
// opened, and the fingerprint is left unmarked so a source added later still looks at it.
func TestFindingReconciler_ProposePullRequest_NoFixSource_NotAttempted(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, gitOpsPolicy(1), gitHubTokenSecret(), vulnReportWithFix(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, Recorder: record.NewFakeRecorder(10)}
	ctx := context.Background()
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0", got)
	}
	got := &candorv1alpha1.Finding{}
	if err := c.Get(ctx, namespacedName(finding), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ProposedPullRequestFingerprint != "" {
		t.Errorf("ProposedPullRequestFingerprint = %q, want it unmarked", got.Status.ProposedPullRequestFingerprint)
	}
}

// A fix from any source is checked before use (issue #209).
func TestFindingReconciler_ProposePullRequest_InvalidFix_OpenerNeverCalled(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, gitOpsPolicy(1), gitHubTokenSecret(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	invalid := func(context.Context, client.Client, *candorv1alpha1.Finding, *candorv1alpha1.GitOpsRepo) (gitops.Fix, bool, error) {
		return gitops.Fix{Repository: testImageRepository, CurrentTag: "v1.0.0", NewTag: "1.2.3 fixes #12"}, true, nil
	}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: invalid, Recorder: record.NewFakeRecorder(10)}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
		t.Fatal(err)
	}
	if got := opener.calls.Load(); got != 0 {
		t.Fatalf("Opener calls = %d, want 0", got)
	}
}

// webhookFinding is a Finding the named policy's webhook endpoint produced, already enriched.
func webhookFinding(policyName string) *candorv1alpha1.Finding {
	finding := findingRecommending("issue-1", candorv1alpha1.ActionProposePullRequest)
	finding.Spec.Source.Provider = webhook.ProviderName
	finding.Spec.Source.RefKind = "WebhookEvent/" + policyName
	finding.Spec.FixedImage = testImageRepository + ":" + testFixedTag
	fp := signal.Fingerprint(signal.Signal{
		Provider: webhook.ProviderName, Namespace: finding.Namespace, Kind: testKind, Name: testResourceName,
		Severity: finding.Spec.Severity, Summary: finding.Spec.Summary, FixedImage: finding.Spec.FixedImage,
	})
	finding.Status.Fingerprint, finding.Status.EnrichedFingerprint = fp, fp
	return finding
}

func webhookPolicy(name, repo string) *candorv1alpha1.SignalPolicy {
	policy := gitOpsPolicy(1)
	policy.Name = name
	policy.Spec.Providers = []string{webhook.ProviderName}
	policy.Spec.WebhookReceiver = &candorv1alpha1.WebhookReceiver{SecretRef: corev1.LocalObjectReference{Name: testSecretName}}
	policy.Spec.GitOpsRepo.Repo = repo
	return policy
}

// A sender holding one policy's secret must not reach another policy's repository, whichever
// policy the namespace lists first.
func TestFindingReconciler_ProposePullRequest_WebhookFinding_UsesAuthenticatingPolicy(t *testing.T) {
	noRepo := webhookPolicy("b-policy", "")
	noRepo.Spec.GitOpsRepo = nil
	noReceiver := webhookPolicy("b-policy", "b-repo")
	noReceiver.Spec.WebhookReceiver = nil

	for name, tt := range map[string]struct {
		second   *candorv1alpha1.SignalPolicy
		wantRepo string
	}{
		"its own repository":            {webhookPolicy("b-policy", "b-repo"), "b-repo"},
		"it has no repository":          {noRepo, ""},
		"it no longer accepts webhooks": {noReceiver, ""},
		"it is gone":                    {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := pullRequestScheme(t)
			finding := webhookFinding("b-policy")
			objs := []client.Object{finding, webhookPolicy("a-policy", "a-repo"), gitHubTokenSecret(), permissiveOperatingPolicy()}
			if tt.second != nil {
				objs = append(objs, tt.second)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
				WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

			opener := &fakeOpener{url: testPRURL}
			r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: gitops.ComputeFix, Recorder: record.NewFakeRecorder(10)}
			if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
				t.Fatal(err)
			}
			if tt.wantRepo == "" {
				if got := opener.calls.Load(); got != 0 {
					t.Fatalf("Opener calls = %d, want 0 (repo %q)", got, opener.repo.Repo)
				}
				return
			}
			if opener.repo == nil || opener.repo.Repo != tt.wantRepo {
				t.Fatalf("opened against %+v, want repo %q", opener.repo, tt.wantRepo)
			}
			if opener.fix.NewTag != testFixedTag {
				t.Errorf("NewTag = %q, want v1.2.0", opener.fix.NewTag)
			}
		})
	}
}

func TestFindingReconciler_ProposePullRequest_NothingToPropose_IsNotRetried(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := webhookFinding(testPolicyName)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, webhookPolicy(testPolicyName, "gitops"), gitHubTokenSecret(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{err: fmt.Errorf("already there: %w", gitops.ErrNothingToPropose)}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: gitops.ComputeFix, Recorder: record.NewFakeRecorder(10)}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
			t.Fatal(err)
		}
	}
	if got := opener.calls.Load(); got != 1 {
		t.Fatalf("Opener calls = %d, want 1", got)
	}
}

// Correcting the policy or the file must bring the pull request back, so nothing is marked.
func TestFindingReconciler_ProposePullRequest_Unpatchable_WarnsAndStaysOpen(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding := findingRecommending("vr-1", candorv1alpha1.ActionProposePullRequest)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, gitOpsPolicy(5), gitHubTokenSecret(), vulnReportWithFix(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	recorder := record.NewFakeRecorder(10)
	opener := &fakeOpener{err: fmt.Errorf("%w: no such path", gitops.ErrUnpatchable)}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: fixFromReport, Recorder: recorder}
	res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: namespacedName(finding)})
	if err != nil || res.RequeueAfter != unpatchableRetryInterval {
		t.Fatalf("Reconcile() = %+v, %v, want a later look and no error", res, err)
	}
	got := &candorv1alpha1.Finding{}
	if err := c.Get(t.Context(), namespacedName(finding), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.ProposedPullRequestFingerprint != "" {
		t.Error("the fingerprint was marked")
	}
	if len(recorder.Events) != 1 {
		t.Errorf("events = %d, want 1", len(recorder.Events))
	}
}

func TestFindingReconciler_ProposePullRequest_HeldBack_LeavesFingerprintUnmarked(t *testing.T) {
	for name, change := range map[string]func(*candorv1alpha1.Finding, *candorv1alpha1.SignalPolicy){
		"resolved": func(f *candorv1alpha1.Finding, _ *candorv1alpha1.SignalPolicy) {
			f.Status.VerificationOutcome = signal.VerificationResolved
		},
		"policy names another image": func(_ *candorv1alpha1.Finding, p *candorv1alpha1.SignalPolicy) {
			p.Spec.GitOpsRepo.ImageRepository = "ghcr.io/foo/typo"
		},
		"spec newer than fingerprint": func(f *candorv1alpha1.Finding, _ *candorv1alpha1.SignalPolicy) {
			f.Spec.FixedImage = testImageRepository + ":v1.3.0"
		},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := pullRequestScheme(t)
			finding, policy := webhookFinding(testPolicyName), webhookPolicy(testPolicyName, "gitops")
			change(finding, policy)
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(finding, policy, gitHubTokenSecret(), permissiveOperatingPolicy()).
				WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

			opener := &fakeOpener{url: testPRURL}
			r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: gitops.ComputeFix, Recorder: record.NewFakeRecorder(10)}
			res, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: namespacedName(finding)})
			if err != nil || res.RequeueAfter != 0 {
				t.Fatalf("Reconcile() = %+v, %v, want it to wait for an event", res, err)
			}
			got := &candorv1alpha1.Finding{}
			if err := c.Get(t.Context(), namespacedName(finding), got); err != nil {
				t.Fatal(err)
			}
			if opener.calls.Load() != 0 || got.Status.ProposedPullRequestFingerprint != "" {
				t.Errorf("Opener calls = %d, marked %q, want no call and no mark", opener.calls.Load(), got.Status.ProposedPullRequestFingerprint)
			}
		})
	}
}

// A corrected policy brings back exactly the Findings whose pull request is still open to attempt.
func TestFindingReconciler_FindingsForPolicy(t *testing.T) {
	waiting := webhookFinding(testPolicyName)
	waiting.Name = "waiting"
	done := webhookFinding(testPolicyName)
	done.Name = "done"
	done.Status.ProposedPullRequestFingerprint = done.Status.Fingerprint
	notify := webhookFinding(testPolicyName)
	notify.Name = "notify"
	notify.Status.Hypotheses[0].RecommendedAction = candorv1alpha1.ActionNotify
	elsewhere := webhookFinding(testPolicyName)
	elsewhere.Name, elsewhere.Namespace = "elsewhere", "another-namespace"

	c := fake.NewClientBuilder().WithScheme(pullRequestScheme(t)).WithObjects(waiting, done, notify, elsewhere).Build()
	got := (&FindingReconciler{Client: c}).findingsForPolicy(t.Context(), webhookPolicy(testPolicyName, "gitops"))
	if len(got) != 1 || got[0].NamespacedName != namespacedName(waiting) {
		t.Errorf("requests = %v, want only %v", got, namespacedName(waiting))
	}
}

// Attempts the cluster-wide budget refuses must not use up the namespace's own.
func TestFindingReconciler_ProposePullRequest_GlobalBudgetRefusal_RefundsTheNamespace(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding, policy := webhookFinding(testPolicyName), webhookPolicy(testPolicyName, "gitops")
	global := permissiveOperatingPolicy()
	global.Spec.PullRequestRateLimit.MaxPullRequests = 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(finding, policy, gitHubTokenSecret(), global).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: gitops.ComputeFix, Recorder: record.NewFakeRecorder(10)}
	for range 3 {
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: namespacedName(finding)}); err != nil {
			t.Fatal(err)
		}
	}
	got := &candorv1alpha1.SignalPolicy{}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(policy), got); err != nil {
		t.Fatal(err)
	}
	if opener.calls.Load() != 0 || got.Status.PullRequestsOpened != 0 {
		t.Errorf("Opener calls = %d, PullRequestsOpened = %d, want 0 and 0", opener.calls.Load(), got.Status.PullRequestsOpened)
	}
}

// A cluster-wide budget that could not be written refuses the attempt as well, and the retry must
// still find the namespace's budget there.
func TestFindingReconciler_ProposePullRequest_GlobalBudgetError_RefundsTheNamespace(t *testing.T) {
	scheme := pullRequestScheme(t)
	finding, policy := webhookFinding(testPolicyName), webhookPolicy(testPolicyName, "gitops")
	failed := false
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(finding, policy, gitHubTokenSecret(), permissiveOperatingPolicy()).
		WithStatusSubresource(&candorv1alpha1.Finding{}, &candorv1alpha1.SignalPolicy{}, &candorv1alpha1.OperatingPolicy{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*candorv1alpha1.OperatingPolicy); ok && !failed {
					failed = true
					return errors.New("status write failed")
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).Build()

	opener := &fakeOpener{url: testPRURL}
	r := &FindingReconciler{Client: c, Scheme: scheme, LLM: &countingLLM{resp: llm.Response{}}, GitOps: opener, ComputeFix: gitops.ComputeFix, Recorder: record.NewFakeRecorder(10)}
	req := ctrl.Request{NamespacedName: namespacedName(finding)}
	if _, err := r.Reconcile(t.Context(), req); err == nil {
		t.Fatal("first Reconcile() returned no error, want the failed write so that it is retried")
	}
	got := &candorv1alpha1.SignalPolicy{}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(policy), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.PullRequestsOpened != 0 {
		t.Errorf("PullRequestsOpened = %d after the failed write, want 0", got.Status.PullRequestsOpened)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if opener.calls.Load() != 1 {
		t.Errorf("Opener calls = %d after the retry, want 1", opener.calls.Load())
	}
}
