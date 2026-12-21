package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
)

var (
	// ErrNothingToPropose is wrapped by an Opener's error when there is no pull request to open: the
	// file already holds the new tag or a later one, or the same change was proposed before and its
	// pull request is closed. The caller treats it as "no fix", not as a failure to retry.
	ErrNothingToPropose = errors.New("nothing to propose")
	// ErrUnpatchable is wrapped by an Opener's error when the value at GitOpsRepo.YAMLPath cannot be
	// replaced: the path is not in the file, or what it holds is not an image tag. Retrying soon does
	// not help, but correcting the policy or the file does, so it is not the Finding's final outcome.
	ErrUnpatchable = errors.New("cannot patch the file")
	// ErrNotAllowed is returned by an Opener when Spend refused the attempt.
	ErrNotAllowed = errors.New("pull request not allowed")
)

// Spend is called by an Opener once, right before its first write, and says whether that write is
// allowed. It is where the caller charges its budgets, so an attempt that turns out to need no pull
// request, or that continues one already paid for, costs nothing.
type Spend func(context.Context) (bool, error)

// forge is what propose needs from GitHub or GitLab, for one repository.
type forge interface {
	// readFile returns the file at GitOpsRepo.Path on branch, and the version updateFile needs to
	// refuse overwriting a change made since.
	readFile(ctx context.Context, branch string) (raw []byte, version string, err error)
	// pullRequest looks for pull requests from branch of this repository, not of a fork. openURL is
	// the open one's; closed reports whether there is a closed or merged one.
	pullRequest(ctx context.Context, branch string) (openURL string, closed bool, err error)
	branchExists(ctx context.Context, branch string) (bool, error)
	createBranch(ctx context.Context, branch, base string) error
	updateFile(ctx context.Context, branch, message, version string, content []byte) error
	createPullRequest(ctx context.Context, branch, base, title, body string) (url string, err error)
}

// propose opens a pull request carrying fix, or finds the one that already does. Every step looks at
// what an earlier attempt left behind, so an attempt that failed halfway is continued, not repeated.
// created is false when the pull request was already open.
func propose(ctx context.Context, f forge, repo *candorv1alpha1.GitOpsRepo, fix Fix, finding *candorv1alpha1.Finding, spend Spend) (url string, created bool, err error) {
	base := baseBranch(repo)

	// Read and patch before any write, so a file that cannot be patched leaves no branch behind.
	raw, version, err := f.readFile(ctx, base)
	if err != nil {
		return "", false, fmt.Errorf("getting %s: %w", repo.Path, err)
	}
	patched, fix, err := patchTag(raw, repo, fix)
	if err != nil {
		return "", false, err
	}

	branch := branchName(repo, fix)
	openURL, closed, err := f.pullRequest(ctx, branch)
	if err != nil {
		return "", false, fmt.Errorf("looking for a pull request from %s: %w", branch, err)
	}
	if openURL != "" {
		return openURL, false, nil
	}
	// Someone closed the change to this tag, or merged it and went back. Either way they decided.
	if closed {
		return "", false, fmt.Errorf("the pull request from %s is closed: %w", branch, ErrNothingToPropose)
	}

	exists, err := f.branchExists(ctx, branch)
	if err != nil {
		return "", false, fmt.Errorf("looking for branch %s: %w", branch, err)
	}
	if exists {
		// An earlier attempt created the branch and may have updated the file on it.
		if raw, version, err = f.readFile(ctx, branch); err != nil {
			return "", false, fmt.Errorf("getting %s on %s: %w", repo.Path, branch, err)
		}
		// Someone may have pushed to it too, so what it holds gets the same checks as the base.
		_, onBranch, err := replaceYAMLPath(raw, repo.YAMLPath, fix.NewTag)
		if err == nil && onBranch == fix.NewTag {
			patched = raw
		} else if patched, _, err = patchTag(raw, repo, fix); err != nil {
			return "", false, fmt.Errorf("on branch %s: %w", branch, err)
		}
	} else {
		allowed, err := spend(ctx)
		if err != nil {
			return "", false, err
		}
		if !allowed {
			return "", false, ErrNotAllowed
		}
		if err := f.createBranch(ctx, branch, base); err != nil {
			return "", false, fmt.Errorf("creating branch %s: %w", branch, err)
		}
	}

	title := prTitle(fix)
	if !bytes.Equal(raw, patched) {
		if err := f.updateFile(ctx, branch, title, version, patched); err != nil {
			return "", false, fmt.Errorf("updating %s on %s: %w", repo.Path, branch, err)
		}
	}
	url, err = f.createPullRequest(ctx, branch, base, title, prBody(fix, finding))
	if err != nil {
		return "", false, fmt.Errorf("creating pull request: %w", err)
	}
	return url, true, nil
}

// patchTag sets the value at repo.YAMLPath in raw to fix.NewTag. It returns the patched file and
// fix with CurrentTag set to the value the file held.
func patchTag(raw []byte, repo *candorv1alpha1.GitOpsRepo, fix Fix) ([]byte, Fix, error) {
	patched, current, err := replaceYAMLPath(raw, repo.YAMLPath, fix.NewTag)
	if err != nil {
		return nil, fix, fmt.Errorf("%w: %s at %s: %w", ErrUnpatchable, repo.Path, repo.YAMLPath, err)
	}
	if current == fix.NewTag {
		return nil, fix, fmt.Errorf("%s at %s already holds %s: %w", repo.Path, repo.YAMLPath, fix.NewTag, ErrNothingToPropose)
	}
	// The current value goes into the title and commit message too, so it is checked like the new
	// tag. Empty is fine: charts use it for "the chart's own version".
	if current != "" && !tagPattern.MatchString(current) {
		return nil, fix, fmt.Errorf("%w: %s at %s does not hold an image tag", ErrUnpatchable, repo.Path, repo.YAMLPath)
	}
	if order, known := compareTags(current, fix.NewTag); known && order > 0 {
		return nil, fix, fmt.Errorf("%s at %s holds %s, later than %s: %w", repo.Path, repo.YAMLPath, current, fix.NewTag, ErrNothingToPropose)
	}
	fix.CurrentTag = current
	return patched, fix, nil
}

// versionTag is a tag that starts with a version of two or more numbers, such as "v1.4.2-alpine". A
// single number could be a date, a build number or a commit hash.
var versionTag = regexp.MustCompile(`^v?([0-9]+(?:\.[0-9]+)+)(?:[-_].*)?$`)

// compareTags compares the version numbers two tags start with. known is false when their order
// cannot be told: one is not a version, only one starts with a year, they differ in length ("1.25" and "1.25.4"), or they differ
// only after the numbers ("1.5.0-rc1" and "1.5.0").
func compareTags(a, b string) (order int, known bool) {
	ma, mb := versionTag.FindStringSubmatch(a), versionTag.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return 0, false
	}
	na, nb := strings.Split(ma[1], "."), strings.Split(mb[1], ".")
	// A four-digit first number is a year, which says nothing about a tag that has none.
	if len(na) != len(nb) || (len(na[0]) == 4) != (len(nb[0]) == 4) {
		return 0, false
	}
	for i := range na {
		// Compared as text, longer first, so no number is too large.
		x, y := strings.TrimLeft(na[i], "0"), strings.TrimLeft(nb[i], "0")
		if order := cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(x, y)); order != 0 {
			return order, true
		}
	}
	return 0, false
}
