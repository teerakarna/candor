package gitops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/google/go-github/v76/github"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
)

// httpTimeout bounds every GitHub REST call Open makes. Without it, go-github's default client has
// none at all - a hung or slow response during any of the sequential calls in Open would
// block the calling reconcile indefinitely, and FindingReconciler runs with controller-runtime's
// default of one worker, so that stalls every Finding in every namespace, not just this one.
// Matches internal/llm/anthropic's own client timeout.
const httpTimeout = 30 * time.Second

// Opener opens a pull request carrying fix against repo. GitHubOpener is the real implementation;
// tests substitute a fake pointed at an httptest.Server (see github_test.go) - the same
// "fake but interface-real" posture internal/llm.Client already uses, so the reconciler wiring is
// exercised for real without ever making a live GitHub call in CI.
//
// created is false when prURL is a pull request that was already open.
type Opener interface {
	Open(ctx context.Context, token string, repo *candorv1alpha1.GitOpsRepo, fix Fix, finding *candorv1alpha1.Finding, spend Spend) (prURL string, created bool, err error)
}

// GitHubOpener implements Opener against the GitHub REST API via go-github. It authenticates
// per-call with the token the caller supplies (resolved from SignalPolicy.Spec.GitOpsRepo.SecretRef
// by internal/controller.FindingReconciler, which owns all Secret reads) rather than holding one
// fixed client, since different SignalPolicies can name different repos and tokens.
type GitHubOpener struct {
	// BaseURL overrides the GitHub API base URL for tests, pointed at an httptest.Server -
	// repo.Host is the real, user-facing equivalent (GitHub Enterprise), checked first; this field
	// only exists because tests construct a GitHubOpener directly, with no GitOpsRepo in hand yet
	// at that point. Empty means the real public GitHub API.
	BaseURL string
}

func (o *GitHubOpener) Open(ctx context.Context, token string, repo *candorv1alpha1.GitOpsRepo, fix Fix, finding *candorv1alpha1.Finding, spend Spend) (string, bool, error) {
	client := github.NewClient(&http.Client{Timeout: httpTimeout}).WithAuthToken(token)
	apiBaseURL := repo.Host
	if apiBaseURL == "" {
		apiBaseURL = o.BaseURL
	}
	if apiBaseURL != "" {
		// WithEnterpriseURLs, not a raw url.Parse into client.BaseURL: GitHub Enterprise's REST API
		// is only reachable at http(s)://[hostname]/api/v3/ (a plain host or api root gets a 406),
		// and this normalizes that suffix on rather than requiring every repo.Host value to already
		// include it.
		var err error
		client, err = client.WithEnterpriseURLs(apiBaseURL, apiBaseURL)
		if err != nil {
			return "", false, fmt.Errorf("parsing base URL: %w", err)
		}
	}

	return propose(ctx, &gitHubForge{client: client, repo: repo}, repo, fix, finding, spend)
}

type gitHubForge struct {
	client *github.Client
	repo   *candorv1alpha1.GitOpsRepo
}

func (f *gitHubForge) readFile(ctx context.Context, branch string) ([]byte, string, error) {
	content, _, _, err := f.client.Repositories.GetContents(ctx, f.repo.Owner, f.repo.Repo, f.repo.Path, &github.RepositoryContentGetOptions{Ref: branch})
	if err != nil {
		return nil, "", err
	}
	if content == nil {
		return nil, "", errors.New("it is a directory")
	}
	raw, err := content.GetContent()
	return []byte(raw), content.GetSHA(), err
}

func (f *gitHubForge) pullRequest(ctx context.Context, branch string) (openURL string, closed bool, err error) {
	// The head filter needs the owner's current name. The other calls follow GitHub's redirect from
	// an old one, but this filter silently matches nothing.
	current, _, err := f.client.Repositories.Get(ctx, f.repo.Owner, f.repo.Repo)
	if err != nil {
		return "", false, err
	}
	prs, _, err := f.client.PullRequests.List(ctx, f.repo.Owner, f.repo.Repo, &github.PullRequestListOptions{
		State: "all", Head: current.GetOwner().GetLogin() + ":" + branch, PerPage: 100,
	})
	if err != nil {
		return "", false, err
	}
	for _, pr := range prs {
		// GitHub ignores a head filter it does not understand and returns every pull request, and a
		// fork can have a branch of the same name.
		if pr.GetHead().GetRef() != branch || pr.GetHead().GetRepo().GetID() != pr.GetBase().GetRepo().GetID() {
			continue
		}
		if pr.GetState() == "open" {
			return pr.GetHTMLURL(), false, nil
		}
		closed = true
	}
	return "", closed, nil
}

func (f *gitHubForge) branchExists(ctx context.Context, branch string) (bool, error) {
	_, resp, err := f.client.Git.GetRef(ctx, f.repo.Owner, f.repo.Repo, "heads/"+branch)
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

func (f *gitHubForge) createBranch(ctx context.Context, branch, base string) error {
	baseRef, _, err := f.client.Git.GetRef(ctx, f.repo.Owner, f.repo.Repo, "heads/"+base)
	if err != nil {
		return fmt.Errorf("getting base ref heads/%s: %w", base, err)
	}
	_, _, err = f.client.Git.CreateRef(ctx, f.repo.Owner, f.repo.Repo, github.CreateRef{
		Ref: "refs/heads/" + branch,
		SHA: baseRef.GetObject().GetSHA(),
	})
	return err
}

func (f *gitHubForge) updateFile(ctx context.Context, branch, message, version string, content []byte) error {
	_, _, err := f.client.Repositories.UpdateFile(ctx, f.repo.Owner, f.repo.Repo, f.repo.Path, &github.RepositoryContentFileOptions{
		Message: new(message),
		Content: content,
		SHA:     new(version),
		Branch:  new(branch),
	})
	return err
}

func (f *gitHubForge) createPullRequest(ctx context.Context, branch, base, title, body string) (string, error) {
	pr, _, err := f.client.PullRequests.Create(ctx, f.repo.Owner, f.repo.Repo, &github.NewPullRequest{
		Title: new(title),
		Head:  new(branch),
		Base:  new(base),
		Body:  new(body),
	})
	return pr.GetHTMLURL(), err
}
