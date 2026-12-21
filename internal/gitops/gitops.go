// Package gitops checks a mechanical fix for a Finding and opens a pull request carrying one
// against the configured GitOps repository (docs/design.md's ProposePullRequest action).
//
// A fix never comes from the LLM's hypothesis - a Hypothesis.RecommendedAction is an opinion the
// caller may act on, not a source of the change itself. The patch has to be mechanically derivable
// from the raw signal, or no pull request is opened and the caller degrades to Notify. That's what
// keeps ProposePullRequest from ever emitting an LLM-invented or unfalsifiable change: the model
// can suggest that a fix is warranted, it can never supply the fix.
package gitops

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
)

// Fix is a concrete, single-value image tag bump - the only kind of patch this slice computes.
// Broader patch generation (multi-file, non-image changes) is out of scope until a real need for
// it exists.
type Fix struct {
	// Repository is the image repository the fix applies to, e.g. "ghcr.io/foo/bar".
	Repository string
	// CurrentTag is the tag the GitOps file holds. An Opener fills it in from the file, which is
	// what says what is deployed.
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

// Valid reports whether f's repository and new tag are valid image reference parts. They go into
// the pull request title, the commit message and the GitOps values file, where a line break or
// "fixes #12" would take effect (issue #209), so a fix from any source is checked before it is
// used. The current tag is checked by patchTag, once it has been read from the file.
func (f Fix) Valid() bool {
	return len(f.Repository) <= maxRepositoryLength && repositoryPattern.MatchString(f.Repository) &&
		tagPattern.MatchString(f.NewTag)
}

// defaultBaseBranch is what GitHubOpener and GitLabOpener target when GitOpsRepo.BaseBranch is
// unset - a shared constant so the two backends can't silently drift on the fallback.
const defaultBaseBranch = "main"

// branchName is the branch both backends create a fix on. It is named after the change, not the
// Finding: several Findings can name the same fixed image, and they share one pull request. The
// current tag is not part of it, or a tag changed by hand would give a second open pull request.
func branchName(repo *candorv1alpha1.GitOpsRepo, fix Fix) string {
	h := sha256.New()
	for _, field := range []string{baseBranch(repo), repo.Path, repo.YAMLPath, fix.Repository, fix.NewTag} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	return "candor/bump-" + hex.EncodeToString(h.Sum(nil))[:12]
}

func baseBranch(repo *candorv1alpha1.GitOpsRepo) string {
	if repo.BaseBranch == "" {
		return defaultBaseBranch
	}
	return repo.BaseBranch
}

// prTitle is the pull/merge request title both backends use.
func prTitle(fix Fix) string {
	if fix.CurrentTag == "" {
		return fmt.Sprintf("candor: set %s to %s", fix.Repository, fix.NewTag)
	}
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
	if fix.CurrentTag == "" {
		fmt.Fprintf(&b, "Sets %s to %s. The file had no tag.\n", codeSpan(fix.Repository), codeSpan(fix.NewTag))
	} else {
		fmt.Fprintf(&b, "Bumps %s from %s to %s.\n", codeSpan(fix.Repository), codeSpan(fix.CurrentTag), codeSpan(fix.NewTag))
	}
	if _, known := compareTags(fix.CurrentTag, fix.NewTag); !known {
		b.WriteString("\nCandor cannot tell from these tags which one is newer. Check that this is not a downgrade.\n")
	}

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
