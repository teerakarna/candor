package gitops

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
	"github.com/teerakarna/candor/internal/llm"
	"github.com/teerakarna/candor/internal/signal"
)

const (
	testNamespace = "team-a"
	testRefName   = "api-abc123"
)

func testFinding(refName string) *candorv1alpha1.Finding {
	return &candorv1alpha1.Finding{
		Name: "finding", Namespace: testNamespace,
		Spec: candorv1alpha1.FindingSpec{
			Source: candorv1alpha1.FindingSource{RefKind: "VulnerabilityReport", RefName: refName},
		},
	}
}

func TestPrBody_IncludesVerificationNoticeAndTraceability(t *testing.T) {
	fix := Fix{Repository: "ghcr.io/foo/bar", CurrentTag: testCurrentTag, NewTag: "v1.0.1"}
	finding := testFinding(testRefName)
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
		"Candor does not check this fix itself",
		"below the policy's minimum severity",
		testNamespace + "/finding",
		shortFingerprint(finding.Status.Fingerprint),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("prBody() missing %q, got:\n%s", want, body)
		}
	}
}

func TestPrBody_NoFingerprint_FallsBackCleanly(t *testing.T) {
	fix := Fix{Repository: "ghcr.io/foo/bar", CurrentTag: testCurrentTag, NewTag: "v1.0.1"}
	finding := testFinding(testRefName)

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
	finding := testFinding(testRefName)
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
	for _, want := range []string{"Candor does not check this fix itself", "[Candor](https://github.com/teerakarna/candor)", "2. 20% confidence"} {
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
	finding := testFinding("r1")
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
	finding := testFinding(testRefName)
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
func TestFix_Valid_RejectsValuesThatAreNotImageReferenceParts(t *testing.T) {
	const repo, tag, fixed = testRepository, testCurrentTag, testNewTag
	for name, fix := range map[string]Fix{
		"closing keyword in new tag":     {repo, tag, "1.2.3 fixes #12"},
		"line break in new tag":          {repo, tag, "1.2.3\n\nfixes #12"},
		"trailing line break":            {repo, tag, "1.2.3\n"},
		"list of new tags":               {repo, tag, "1.2.3, 2.0.0"},
		"mention in new tag":             {repo, tag, "@someone"},
		"tag over 128 characters":        {repo, tag, strings.Repeat("1", 129)},
		"line break in repository":       {"foo/bar\nfixes #12", tag, fixed},
		"space in repository":            {"foo/bar fixes", tag, fixed},
		"tag inside repository":          {"foo/bar:latest", tag, fixed},
		"repository over 255 characters": {"foo/" + strings.Repeat("a", 252), tag, fixed},
		"empty":                          {},
	} {
		t.Run(name, func(t *testing.T) {
			if fix.Valid() {
				t.Fatalf("expected Valid() false for %q", prTitle(fix))
			}
		})
	}
}

func TestFix_Valid_AcceptsValidImageReferenceParts(t *testing.T) {
	for _, repository := range []string{
		"nginx",
		"library/nginx",
		testRepository,
		"localhost:5000/foo/bar",
		"Registry.Example.com/team/app__name/x-y.z--w",
		"[2001:db8::1]:5000/foo",
	} {
		t.Run(repository, func(t *testing.T) {
			if !(Fix{Repository: repository, CurrentTag: "1.25.3-alpine_3.19", NewTag: "_V2.0"}).Valid() {
				t.Fatal("expected Valid() true")
			}
		})
	}
}

func TestPrBody_SaysWhenTheOrderIsUnknown(t *testing.T) {
	for newTag, want := range map[string]bool{testNewTag: false, "latest": true} {
		body := prBody(Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: newTag}, testFinding(testRefName))
		if got := strings.Contains(body, "not a downgrade"); got != want {
			t.Errorf("new tag %q: warning = %v, want %v", newTag, got, want)
		}
	}
}

func TestParseImage(t *testing.T) {
	for ref, want := range map[string][2]string{
		"ghcr.io/foo/api:1.4.3":     {"ghcr.io/foo/api", "1.4.3"},
		"redis:7":                   {"redis", "7"},
		"localhost:5000/foo/api:v1": {"localhost:5000/foo/api", "v1"},
	} {
		repository, tag, ok := ParseImage(ref)
		if !ok || repository != want[0] || tag != want[1] {
			t.Errorf("ParseImage(%q) = %q, %q, %v, want %q", ref, repository, tag, ok, want)
		}
	}
	digest := "@sha256:" + strings.Repeat("a", 64)
	for _, ref := range []string{
		"", "nginx", "localhost:5000/foo", "nginx:", ":1.0", "nginx" + digest, "nginx:1.0" + digest,
		"nginx:1.0 fixes #12", "nginx:1.0\n", "foo bar:1.0",
	} {
		if _, _, ok := ParseImage(ref); ok {
			t.Errorf("ParseImage(%q) ok = true, want false", ref)
		}
	}
}

func TestComputeFix(t *testing.T) {
	const otherRepository = "ghcr.io/foo/worker"
	for name, tt := range map[string]struct {
		fixedImage, imageRepository string
		staleFingerprint            bool
		want                        bool
		wantErr                     error
	}{
		"matching repository":      {testRepository + ":" + testNewTag, testRepository, false, true, nil},
		"no fixed image":           {"", testRepository, false, false, nil},
		"another repository":       {otherRepository + ":" + testNewTag, testRepository, false, false, ErrOtherRepository},
		"no imageRepository set":   {testRepository + ":" + testNewTag, "", false, false, nil},
		"not an image reference":   {testRepository, testRepository, false, false, nil},
		"fingerprint not yet kept": {testRepository + ":" + testNewTag, testRepository, true, false, ErrStaleFinding},
		"fixed image just dropped": {"", testRepository, true, false, ErrStaleFinding},
	} {
		t.Run(name, func(t *testing.T) {
			finding := testFindingForPR()
			finding.Spec.FixedImage = tt.fixedImage
			finding.Status.Fingerprint = signal.Fingerprint(signal.Signal{
				Namespace: finding.Namespace, Summary: finding.Spec.Summary, FixedImage: tt.fixedImage,
			})
			if tt.staleFingerprint {
				finding.Status.Fingerprint = "stale"
			}
			repo := testRepo()
			repo.ImageRepository = tt.imageRepository
			fix, ok, err := ComputeFix(t.Context(), nil, finding, repo)
			if !errors.Is(err, tt.wantErr) || ok != tt.want {
				t.Fatalf("ComputeFix() ok = %v, err = %v, want ok %v, err %v", ok, err, tt.want, tt.wantErr)
			}
			if ok && (fix.Repository != testRepository || fix.NewTag != testNewTag) {
				t.Errorf("ComputeFix() = %+v", fix)
			}
		})
	}
}

// Past the forge's limits the pull request is refused after the budget is spent, on every retry.
func TestPrTitleAndBody_FitTheForgeLimits(t *testing.T) {
	fix := Fix{Repository: strings.Repeat("r", maxRepositoryLength), CurrentTag: strings.Repeat("1", 128), NewTag: strings.Repeat("2", 128)}
	if got := len(prTitle(fix)); got > maxTitleBytes {
		t.Errorf("title is %d bytes, want at most %d", got, maxTitleBytes)
	}
	// Each of these grows in codeBlock: a leading slash gets a backslash, backticks a longer fence.
	for _, text := range []string{"/\n", "`", "\u00e9"} {
		long := strings.Repeat(text, 1<<20)
		finding := testFindingForPR()
		finding.Spec.Summary = long
		finding.Status.Hypotheses = nil
		for range llm.MaxHypotheses {
			finding.Status.Hypotheses = append(finding.Status.Hypotheses, candorv1alpha1.Hypothesis{Cause: long, Rationale: long})
		}
		body := prBody(fix, finding)
		if len(body) > 65536 || !utf8.ValidString(body) {
			t.Errorf("body for %q is %d bytes, valid UTF-8 %v", text, len(body), utf8.ValidString(body))
		}
	}
}
