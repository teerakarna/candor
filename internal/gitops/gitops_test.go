package gitops

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
	"github.com/teerakarna/candor/internal/provider/trivy"
)

const (
	testNamespace = "team-a"
	testRefName   = "api-abc123"
)

func newFakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := candorv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	// Registers the unstructured VulnerabilityReport GVK against the fake client's scheme, the
	// same technique real controller-runtime clients need for any type it doesn't have a compiled
	// Go struct for - matching internal/provider/trivy's own "read as unstructured, no compile-time
	// dependency on Trivy Operator's Go module" posture.
	scheme.AddKnownTypeWithName(trivy.GroupVersionKind, &unstructured.Unstructured{})
	listGVK := trivy.GroupVersionKind
	listGVK.Kind += "List"
	scheme.AddKnownTypeWithName(listGVK, &unstructured.UnstructuredList{})

	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func vulnReport(repository, tag string, fixedVersions ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(trivy.GroupVersionKind)
	u.SetName(testRefName)
	u.SetNamespace(testNamespace)
	_ = unstructured.SetNestedField(u.Object, repository, "report", "artifact", "repository")
	_ = unstructured.SetNestedField(u.Object, tag, "report", "artifact", "tag")

	vulns := make([]any, 0, len(fixedVersions))
	for _, fv := range fixedVersions {
		v := map[string]any{}
		if fv != "" {
			v["fixedVersion"] = fv
		}
		vulns = append(vulns, v)
	}
	_ = unstructured.SetNestedSlice(u.Object, vulns, "report", "vulnerabilities")
	return u
}

func testFinding(refKind, refName string) *candorv1alpha1.Finding {
	return &candorv1alpha1.Finding{
		Name: "finding", Namespace: testNamespace,
		Spec: candorv1alpha1.FindingSpec{
			Source: candorv1alpha1.FindingSource{RefKind: refKind, RefName: refName},
		},
	}
}

func TestComputeFix_NonTrivySource_NotOK(t *testing.T) {
	c := newFakeClient(t)
	finding := testFinding("FalcoEvent", "whatever")

	_, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected ok=false for a non-Trivy source - ComputeFix only understands VulnerabilityReport so far")
	}
}

func TestComputeFix_SourceObjectMissing_NotOK(t *testing.T) {
	c := newFakeClient(t)
	finding := testFinding("VulnerabilityReport", "does-not-exist")

	_, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected ok=false when the source VulnerabilityReport no longer exists")
	}
}

func TestComputeFix_UniformFixedVersion_ComputesFix(t *testing.T) {
	report := vulnReport(testRepository, "v1.0.0", "v1.2.0", "v1.2.0")
	c := newFakeClient(t, report)
	finding := testFinding("VulnerabilityReport", testRefName)

	fix, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("expected ok=true - every vulnerability agrees on fixedVersion v1.2.0")
	}
	want := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}
	if fix != want {
		t.Errorf("ComputeFix() = %+v, want %+v", fix, want)
	}
}

func TestComputeFix_DisagreeingFixedVersions_NotOK(t *testing.T) {
	report := vulnReport(testRepository, "v1.0.0", "v1.2.0", "v1.3.0")
	c := newFakeClient(t, report)
	finding := testFinding("VulnerabilityReport", testRefName)

	_, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected ok=false - a single tag bump cannot resolve two vulnerabilities with different fixes")
	}
}

func TestComputeFix_NoFixedVersionReported_NotOK(t *testing.T) {
	report := vulnReport(testRepository, "v1.0.0", "")
	c := newFakeClient(t, report)
	finding := testFinding("VulnerabilityReport", testRefName)

	_, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected ok=false - no vulnerability names a fix at all")
	}
}

func TestComputeFix_FixedVersionMatchesCurrentTag_NotOK(t *testing.T) {
	report := vulnReport(testRepository, "v1.2.0", "v1.2.0")
	c := newFakeClient(t, report)
	finding := testFinding("VulnerabilityReport", testRefName)

	_, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected ok=false - the reported fix is already deployed, nothing to patch")
	}
}

func TestComputeFix_MissingArtifactInfo_NotOK(t *testing.T) {
	report := vulnReport("", "", "v1.2.0")
	c := newFakeClient(t, report)
	finding := testFinding("VulnerabilityReport", testRefName)

	_, ok, err := ComputeFix(context.Background(), c, finding)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("expected ok=false when the report names no repository/tag")
	}
}

func TestPrBody_IncludesVerificationNoticeAndTraceability(t *testing.T) {
	fix := Fix{Repository: "ghcr.io/foo/bar", CurrentTag: "v1.0.0", NewTag: "v1.0.1"}
	finding := testFinding("VulnerabilityReport", testRefName)
	finding.Spec.Summary = "CVE-2024-XXXXX in libfoo"
	finding.Status.Fingerprint = "abcdef0123456789abcdef0123456789"
	finding.Status.Hypotheses = []candorv1alpha1.Hypothesis{
		{Cause: "outdated libfoo", Confidence: 80, Rationale: "CVE fixed in a newer release", RecommendedAction: candorv1alpha1.ActionProposePullRequest},
	}

	body := prBody(fix, finding)

	for _, want := range []string{
		"CVE-2024-XXXXX in libfoo",
		"Bumps `ghcr.io/foo/bar` from `v1.0.0` to `v1.0.1`.",
		"Cause: outdated libfoo",
		"Rationale: CVE fixed in a newer release",
		"1. 80% confidence",
		"verified after merge",
		"Resolved or Recurred",
		testNamespace + "/finding",
		shortFingerprint(finding.Status.Fingerprint),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("prBody() missing %q, got:\n%s", want, body)
		}
	}
}

func TestPrBody_NoFingerprint_FallsBackCleanly(t *testing.T) {
	fix := Fix{Repository: "ghcr.io/foo/bar", CurrentTag: "v1.0.0", NewTag: "v1.0.1"}
	finding := testFinding("VulnerabilityReport", testRefName)

	body := prBody(fix, finding)

	if !strings.Contains(body, "fingerprint `unknown`") {
		t.Errorf("prBody() with no fingerprint set should fall back to the same \"unknown\" label shortFingerprint uses elsewhere, got:\n%s", body)
	}
}

// outsideCode returns the parts of a markdown document that are not inside a fenced code block or
// an inline code span, using the same rules a renderer does: a fence closes only on a line of at
// least as many backticks, a span only on a run of exactly as many.
func outsideCode(t *testing.T, body string) string {
	t.Helper()
	var out strings.Builder
	fence := 0
	for line := range strings.SplitSeq(body, "\n") {
		trimmed := strings.TrimLeft(line, " ")
		ticks := len(trimmed) - len(strings.TrimLeft(trimmed, "`"))
		if fence > 0 {
			if ticks >= fence && strings.TrimSpace(trimmed[ticks:]) == "" {
				fence = 0
			}
			continue
		}
		if ticks >= 3 && !strings.Contains(trimmed[ticks:], "`") {
			fence = ticks
			continue
		}
		for i := 0; i < len(line); {
			if line[i] != '`' {
				out.WriteByte(line[i])
				i++
				continue
			}
			n := 0
			for i+n < len(line) && line[i+n] == '`' {
				n++
			}
			rest := line[i+n:]
			end := -1
			for j := 0; j < len(rest); {
				if rest[j] != '`' {
					j++
					continue
				}
				m := 0
				for j+m < len(rest) && rest[j+m] == '`' {
					m++
				}
				if m == n {
					end = j
					break
				}
				j += m
			}
			if end < 0 {
				out.WriteString(line[i : i+n])
				i += n
				continue
			}
			i += n + end + n
		}
		out.WriteByte('\n')
	}
	if fence > 0 {
		t.Errorf("a code fence is left open at the end of the body:\n%s", body)
	}
	return out.String()
}

func TestPrBody_UntrustedTextDoesNotRenderAsMarkup(t *testing.T) {
	const hostile = "see ```\n@octocat [click](https://evil.example) ![x](https://evil.example/i.png) **bold** `` ` ````\n\n# heading\r\n<img src=x>"
	fix := Fix{Repository: "ghcr.io/foo/bar` @octocat [a](https://evil.example)\n\n# h", CurrentTag: "`v1`", NewTag: "v2``"}
	finding := testFinding("VulnerabilityReport", testRefName)
	finding.Spec.Summary = hostile
	finding.Status.Fingerprint = "abcdef0123456789abcdef0123456789"
	finding.Status.Hypotheses = []candorv1alpha1.Hypothesis{
		{Cause: hostile, Confidence: 80, Rationale: hostile},
		{Cause: "ends inside a fence ```", Confidence: 20, Rationale: "~~~\n```"},
	}

	body := prBody(fix, finding)
	rendered := outsideCode(t, body)

	for _, markup := range []string{"@octocat", "evil.example", "**bold**", "# h", "<img", "~~~"} {
		if strings.Contains(rendered, markup) {
			t.Errorf("%q is outside any code block or span, so it would render as markup. Outside code:\n%s\nBody:\n%s", markup, rendered, body)
		}
	}
	// What Candor itself writes after the untrusted text still renders.
	for _, want := range []string{"verified after merge", "[Candor](https://github.com/teerakarna/candor)", "2. 20% confidence"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("%q should be outside code, as Candor's own text. Outside code:\n%s", want, rendered)
		}
	}
}

func TestCodeSpan(t *testing.T) {
	for in, want := range map[string]string{
		"v9.9.9": "`v9.9.9`",
		"a`b":    "``a`b``",
		"`v1`":   "`` `v1` ``",
		"a\n\nb": "`a b`",
		"":       "` `",
		"v2``":   "``` v2`` ```",
	} {
		if got := codeSpan(in); got != want {
			t.Errorf("codeSpan(%q) = %q, want %q", in, got, want)
		}
	}
}

// A text made of backticks must not be tripled by the fences around it.
func TestPrBody_LongBacktickRunsDoNotGrowTheBody(t *testing.T) {
	long := strings.Repeat("`", 8192)
	finding := testFinding("VulnerabilityReport", "r1")
	finding.Spec.Summary = long
	for range 3 {
		finding.Status.Hypotheses = append(finding.Status.Hypotheses,
			candorv1alpha1.Hypothesis{Cause: "c", Confidence: 50, Rationale: long})
	}

	body := prBody(Fix{Repository: long, CurrentTag: long, NewTag: long}, finding)

	if len(body) > 2000 {
		t.Errorf("body is %d bytes, want the runs cut", len(body))
	}
	if got := longestBacktickRun(body); got != maxBacktickRun+1 {
		t.Errorf("longest backtick run = %d, want a fence of %d around the cut text", got, maxBacktickRun+1)
	}
	outsideCode(t, body)
}

func TestPrBody_NoLineOfUntrustedTextStartsWithASlash(t *testing.T) {
	const hostile = "/approve\n  /merge\n```\n/assign @octocat\r\n\t/close"
	fix := Fix{Repository: "/label ~x", CurrentTag: "/approve", NewTag: "v2"}
	finding := testFinding("VulnerabilityReport", testRefName)
	finding.Spec.Summary = hostile
	finding.Status.Hypotheses = []candorv1alpha1.Hypothesis{{Cause: hostile, Confidence: 80, Rationale: hostile}}

	body := prBody(fix, finding)

	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "/") {
			t.Errorf("line %q starts with a slash, which GitLab reads as a quick action. Body:\n%s", line, body)
		}
	}
	if !strings.Contains(body, `\/approve`) {
		t.Errorf("the text should still be there, marked rather than dropped. Body:\n%s", body)
	}
}

// Issue #209: these values reach the pull request title, the commit message and the values file.
func TestComputeFix_ValueThatIsNotAnImageReferencePart_NotOK(t *testing.T) {
	const repo, tag, fixed = testRepository, testCurrentTag, testNewTag
	for name, v := range map[string]struct{ repository, tag, fixed string }{
		"closing keyword in fixed version": {repo, tag, "1.2.3 fixes #12"},
		"line break in fixed version":      {repo, tag, "1.2.3\n\nfixes #12"},
		"trailing line break":              {repo, tag, "1.2.3\n"},
		"list of fixed versions":           {repo, tag, "1.2.3, 2.0.0"},
		"mention in fixed version":         {repo, tag, "@someone"},
		"tag over 128 characters":          {repo, tag, strings.Repeat("1", 129)},
		"closing keyword in current tag":   {repo, "v1 closes #3", fixed},
		"line break in repository":         {"foo/bar\nfixes #12", tag, fixed},
		"space in repository":              {"foo/bar fixes", tag, fixed},
		"tag inside repository":            {"foo/bar:latest", tag, fixed},
		"repository over 255 characters":   {"foo/" + strings.Repeat("a", 252), tag, fixed},
	} {
		t.Run(name, func(t *testing.T) {
			c := newFakeClient(t, vulnReport(v.repository, v.tag, v.fixed))
			fix, ok, err := ComputeFix(context.Background(), c, testFinding("VulnerabilityReport", testRefName))
			if err != nil {
				t.Fatalf("ComputeFix: %v", err)
			}
			if ok {
				t.Fatalf("expected ok=false, got %q", prTitle(fix))
			}
		})
	}
}

func TestComputeFix_ValidImageReferenceParts_ComputesFix(t *testing.T) {
	for _, repository := range []string{
		"nginx",
		"library/nginx",
		testRepository,
		"localhost:5000/foo/bar",
		"Registry.Example.com/team/app__name/x-y.z--w",
		"[2001:db8::1]:5000/foo",
	} {
		t.Run(repository, func(t *testing.T) {
			c := newFakeClient(t, vulnReport(repository, "1.25.3-alpine_3.19", "_V2.0"))
			_, ok, err := ComputeFix(context.Background(), c, testFinding("VulnerabilityReport", testRefName))
			if err != nil {
				t.Fatalf("ComputeFix: %v", err)
			}
			if !ok {
				t.Fatal("expected ok=true")
			}
		})
	}
}
