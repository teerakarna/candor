// Package gitops computes concrete, mechanical fixes for a Finding and opens a pull request
// carrying one against the configured GitOps repository (docs/design.md's ProposePullRequest
// action).
//
// ComputeFix deliberately never uses the LLM's hypothesis to decide what to patch - a
// Hypothesis.RecommendedAction is an opinion the caller may act on, not a source of the change
// itself. The patch has to be mechanically derivable from the raw signal or ComputeFix returns
// ok=false, and the caller degrades to Notify. That's what keeps ProposePullRequest from ever
// emitting an LLM-invented or unfalsifiable change: the model can suggest that a fix is warranted,
// it can never supply the fix.
package gitops

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
	"github.com/teerakarna/candor/internal/provider/trivy"
)

// Fix is a concrete, single-value image tag bump - the only kind of patch this slice computes.
// Broader patch generation (multi-file, non-image changes) is out of scope until a real need for
// it exists.
type Fix struct {
	// Repository is the image repository the fix applies to, e.g. "ghcr.io/foo/bar".
	Repository string
	// CurrentTag is the tag currently deployed.
	CurrentTag string
	// NewTag is the tag to patch the GitOps repo to.
	NewTag string
}

// The grammar of an image reference's repository and tag, as in github.com/distribution/reference.
const (
	domainLabel   = `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?`
	domain        = `(?:` + domainLabel + `(?:\.` + domainLabel + `)*|\[[a-fA-F0-9:]+\])(?::[0-9]+)?`
	pathComponent = `[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*`

	maxRepositoryLength = 255
)

var (
	repositoryPattern = regexp.MustCompile(`^(?:` + domain + `/)?` + pathComponent + `(?:/` + pathComponent + `)*$`)
	tagPattern        = regexp.MustCompile(`^\w[\w.-]{0,127}$`)
)

// ComputeFix derives a Fix for finding by re-fetching the raw signal object its
// FindingSource.RefKind/RefName point at (see that field's doc comment: it exists precisely for
// traceability back to raw evidence). Returns ok=false, not an error, whenever no concrete fix can
// be established:
//   - the source isn't a Trivy VulnerabilityReport (the only provider ComputeFix understands so
//     far - matching internal/provider's "unrecognised, so skip" stance elsewhere in this
//     codebase);
//   - the source object no longer exists;
//   - the report doesn't name an image repository/tag;
//   - the repository, the current tag or the fixed version is not a valid image reference part.
//     All three come from the scanner and go into the pull request title, the commit message and
//     the GitOps values file, where a line break or "fixes #12" would take effect (issue #209);
//   - the vulnerabilities driving this Finding don't agree on a single fixed version - a
//     container image can carry multiple distinct vulnerable packages with different fixes, and
//     bumping to any one of them would not actually resolve the finding. Only a report where every
//     reported vulnerability points at the same fixedVersion produces an unambiguous, mechanical
//     patch.
func ComputeFix(ctx context.Context, c client.Client, finding *candorv1alpha1.Finding) (Fix, bool, error) {
	if finding.Spec.Source.RefKind != trivy.GroupVersionKind.Kind {
		return Fix{}, false, nil
	}

	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(trivy.GroupVersionKind)
	if err := c.Get(ctx, client.ObjectKey{Namespace: finding.Namespace, Name: finding.Spec.Source.RefName}, u); err != nil {
		if apierrors.IsNotFound(err) {
			return Fix{}, false, nil
		}
		return Fix{}, false, fmt.Errorf("getting VulnerabilityReport %s/%s: %w", finding.Namespace, finding.Spec.Source.RefName, err)
	}

	repository, _, _ := unstructured.NestedString(u.Object, "report", "artifact", "repository")
	tag, _, _ := unstructured.NestedString(u.Object, "report", "artifact", "tag")
	if repository == "" || tag == "" {
		return Fix{}, false, nil
	}
	if len(repository) > maxRepositoryLength || !repositoryPattern.MatchString(repository) || !tagPattern.MatchString(tag) {
		logf.FromContext(ctx).Info("no fix: the report's repository or tag is not a valid image reference part",
			"repository", repository, "tag", tag)
		return Fix{}, false, nil
	}

	vulnerabilities, _, _ := unstructured.NestedSlice(u.Object, "report", "vulnerabilities")
	fixedVersion, ok := uniformFixedVersion(vulnerabilities)
	if !ok || fixedVersion == tag {
		return Fix{}, false, nil
	}
	if !tagPattern.MatchString(fixedVersion) {
		logf.FromContext(ctx).Info("no fix: the fixed version is not a valid image tag", "fixedVersion", fixedVersion)
		return Fix{}, false, nil
	}

	return Fix{Repository: repository, CurrentTag: tag, NewTag: fixedVersion}, true, nil
}

// defaultBaseBranch is what GitHubOpener and GitLabOpener target when GitOpsRepo.BaseBranch is
// unset - a shared constant so the two backends can't silently drift on the fallback.
const defaultBaseBranch = "main"

// branchName is the branch both backends create a fix on - fingerprint-suffixed and treated as
// idempotent (see GitHubOpener.Open's own comment on this branch name for the full reasoning: a
// retry after an earlier attempt got partway through must proceed past an already-existing branch,
// not fail permanently).
func branchName(finding *candorv1alpha1.Finding) string {
	return fmt.Sprintf("candor/%s-%s", finding.Name, shortFingerprint(finding.Status.Fingerprint))
}

// prTitle is the pull/merge request title both backends use.
func prTitle(fix Fix) string {
	return fmt.Sprintf("candor: bump %s from %s to %s", fix.Repository, fix.CurrentTag, fix.NewTag)
}

// prBody renders the finding as the pull/merge request description both backends use - "the pull
// request is also a report" (docs/design.md): no new surface for a GitOps team to learn, the
// ranked hypotheses and confidence that would otherwise only live in the Finding object are right
// there in the PR.
func prBody(fix Fix, finding *candorv1alpha1.Finding) string {
	var b strings.Builder
	// The summary comes from a scanner or a webhook sender, the image reference and versions from
	// a scanner's report, and each cause and rationale from the model. None of it is written as
	// markdown: it goes in code blocks and code spans, where an @mention notifies nobody, a link
	// or image does not render, and an unclosed fence or emphasis marker cannot swallow the rest
	// of the description (issue #198).
	fmt.Fprintf(&b, "Candor detected:\n\n%s\n\n", codeBlock(finding.Spec.Summary))
	fmt.Fprintf(&b, "Bumps %s from %s to %s.\n", codeSpan(fix.Repository), codeSpan(fix.CurrentTag), codeSpan(fix.NewTag))

	if len(finding.Status.Hypotheses) > 0 {
		b.WriteString("\nRanked hypotheses:\n")
		for i, h := range finding.Status.Hypotheses {
			fmt.Fprintf(&b, "\n%d. %d%% confidence\n\n%s\n", i+1, h.Confidence,
				codeBlock("Cause: "+h.Cause+"\nRationale: "+h.Rationale))
		}
	}

	// A real differentiator (docs/design.md pillar 4) that was previously invisible in the one
	// place a reviewer is actually looking: nothing told them this fix gets checked for real
	// after merge. Stated here, not just left to candor_verification_transitions_total.
	b.WriteString("\n---\nThis fix will be verified after merge: once the image updates, Candor " +
		"re-checks the underlying scan and marks this Finding Resolved or Recurred.\n")
	fmt.Fprintf(&b, "\nOpened automatically by [Candor](https://github.com/teerakarna/candor) for Finding `%s/%s` (fingerprint `%s`).\n",
		finding.Namespace, finding.Name, shortFingerprint(finding.Status.Fingerprint))
	return b.String()
}

// maxBacktickRun is the longest run of backticks kept in untrusted text. A code block's fence
// has to be longer than any run inside it and is written twice, so without a limit a text made
// of backticks takes three times its own size and can push the description past what the forge
// accepts.
const maxBacktickRun = 16

var longBacktickRun = regexp.MustCompile(fmt.Sprintf("`{%d,}", maxBacktickRun+1))

// capBacktickRuns cuts every longer run of backticks in s down to maxBacktickRun.
func capBacktickRuns(s string) string {
	return longBacktickRun.ReplaceAllLiteralString(s, strings.Repeat("`", maxBacktickRun))
}

// longestBacktickRun is the length of the longest run of consecutive backticks in s.
func longestBacktickRun(s string) int {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return longest
}

// codeBlock wraps untrusted text in a fenced code block whose fence is longer than any run of
// backticks in the text, so nothing in the text can close it. Carriage returns are dropped: a
// bare one is a line ending in markdown.
func codeBlock(s string) string {
	s = capBacktickRuns(strings.ReplaceAll(s, "\r", ""))
	// GitLab runs a line that starts with a slash as a quick action (/approve, /merge, /assign)
	// when a merge request is created, as the token's user. It is documented to skip code blocks,
	// but that is not something to rest on for text an attacker controls, so such a line gets a
	// visible backslash in front and is no longer a command wherever it ends up.
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "/") {
			lines[i] = `\` + line
		}
	}
	s = strings.Join(lines, "\n")
	fence := strings.Repeat("`", max(3, longestBacktickRun(s)+1))
	return fence + "text\n" + s + "\n" + fence
}

// codeSpan wraps a short untrusted value in an inline code span. Line breaks become spaces,
// because a blank line would end the paragraph and the span with it, and the delimiter is longer
// than any run of backticks in the value.
func codeSpan(s string) string {
	s = capBacktickRuns(strings.Join(strings.Fields(s), " "))
	delim := strings.Repeat("`", longestBacktickRun(s)+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		// A span cannot start or end with a backtick next to its delimiter; one space each side
		// is stripped again when it renders.
		s = " " + s + " "
	}
	if s == "" {
		// An empty span would render as the bare delimiters.
		s = " "
	}
	return delim + s + delim
}

// shortFingerprint truncates a fingerprint hash for use in a branch name - full-length is
// unnecessary and makes branch names unwieldy; empty input (a Finding reconciled before its
// fingerprint was ever set) falls back to a fixed label rather than producing a malformed name.
func shortFingerprint(fingerprint string) string {
	const length = 12
	if fingerprint == "" {
		return "unknown"
	}
	if len(fingerprint) <= length {
		return fingerprint
	}
	return fingerprint[:length]
}

// uniformFixedVersion returns the single non-empty fixedVersion every vulnerability in the list
// agrees on, or ok=false if none is set or they disagree.
func uniformFixedVersion(vulnerabilities []any) (fixedVersion string, ok bool) {
	for _, v := range vulnerabilities {
		m, isMap := v.(map[string]any)
		if !isMap {
			continue
		}
		fv, _ := m["fixedVersion"].(string)
		if fv == "" {
			continue
		}
		if fixedVersion == "" {
			fixedVersion = fv
		} else if fixedVersion != fv {
			return "", false
		}
	}
	return fixedVersion, fixedVersion != ""
}
