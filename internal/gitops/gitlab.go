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

package gitops

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"

	gitlab "gitlab.com/gitlab-org/api/client-go"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
)

// GitLabOpener implements Opener against the GitLab REST API. Same per-call authentication and
// sequence of steps (propose) as GitHubOpener.
type GitLabOpener struct{}

func (o *GitLabOpener) Open(ctx context.Context, token string, repo *candorv1alpha1.GitOpsRepo, fix Fix, finding *candorv1alpha1.Finding, spend Spend) (string, bool, error) {
	opts := []gitlab.ClientOptionFunc{
		gitlab.WithHTTPClient(&http.Client{Timeout: httpTimeout}),
		// The client library wraps every call in retryablehttp, which retries a failing request
		// up to 5 times with backoff by default - httpTimeout would then bound each individual
		// attempt, not the call as a whole, so a degraded GitLab instance returning 5xx/429
		// repeatedly could hold Open() open for several minutes rather than ~httpTimeout, exactly
		// what httpTimeout's own doc comment (github.go) says it exists to prevent. Disabled to
		// match GitHubOpener's own behavior (go-github doesn't retry), not because retries are
		// never useful - keeps this handler's single-bounded-call assumption true for both
		// backends alike, matching how the rest of this project treats a slow apiserver-adjacent
		// call (one bounded attempt, no built-in retry) rather than introducing new resilience
		// semantics for only one of the two.
		gitlab.WithoutRetries(),
	}
	if repo.Host != "" {
		opts = append(opts, gitlab.WithBaseURL(repo.Host))
	}
	client, err := gitlab.NewClient(token, opts...)
	if err != nil {
		return "", false, fmt.Errorf("building GitLab client: %w", err)
	}

	// GitLab's project path, not a numeric ID - Owner may itself be a multi-segment namespace path
	// for a project nested in a subgroup (see GitOpsRepo.Owner's own doc comment). The client
	// library url-encodes this internally (gitlab.PathEscape), so a plain "owner/repo" string is
	// the correct thing to pass, not something this code needs to encode itself.
	project := repo.Owner + "/" + repo.Repo

	return propose(ctx, &gitLabForge{client: client, project: project, path: repo.Path}, repo, fix, finding, spend)
}

type gitLabForge struct {
	client  *gitlab.Client
	project string
	path    string
}

// readFile's version is the file's last commit, GitLab's optimistic-concurrency guard: without it a
// write between the read and updateFile is silently overwritten instead of rejected.
func (f *gitLabForge) readFile(ctx context.Context, branch string) ([]byte, string, error) {
	file, _, err := f.client.RepositoryFiles.GetFile(f.project, f.path, &gitlab.GetFileOptions{Ref: &branch}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, "", err
	}
	raw, err := decodeFileContent(file)
	return raw, file.LastCommitID, err
}

func (f *gitLabForge) pullRequest(ctx context.Context, branch string) (openURL string, closed bool, err error) {
	mrs, _, err := f.client.MergeRequests.ListProjectMergeRequests(f.project, &gitlab.ListProjectMergeRequestsOptions{
		State: new("all"), SourceBranch: &branch, PerPage: 100,
	}, gitlab.WithContext(ctx))
	if err != nil {
		return "", false, err
	}
	for _, mr := range mrs {
		// A fork can have a branch of the same name.
		if mr.SourceBranch != branch || mr.SourceProjectID != mr.TargetProjectID {
			continue
		}
		if mr.State == "opened" || mr.State == "locked" {
			return mr.WebURL, false, nil
		}
		closed = true
	}
	return "", closed, nil
}

func (f *gitLabForge) branchExists(ctx context.Context, branch string) (bool, error) {
	_, resp, err := f.client.Branches.GetBranch(f.project, branch, gitlab.WithContext(ctx))
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

func (f *gitLabForge) createBranch(ctx context.Context, branch, base string) error {
	// Ref takes a branch name directly, so base does not have to be resolved to a commit first.
	_, _, err := f.client.Branches.CreateBranch(f.project, &gitlab.CreateBranchOptions{Branch: &branch, Ref: &base}, gitlab.WithContext(ctx))
	return err
}

func (f *gitLabForge) updateFile(ctx context.Context, branch, message, version string, content []byte) error {
	_, _, err := f.client.RepositoryFiles.UpdateFile(f.project, f.path, &gitlab.UpdateFileOptions{
		Branch:        &branch,
		Content:       new(string(content)),
		CommitMessage: &message,
		LastCommitID:  &version,
	}, gitlab.WithContext(ctx))
	return err
}

func (f *gitLabForge) createPullRequest(ctx context.Context, branch, base, title, body string) (string, error) {
	mr, _, err := f.client.MergeRequests.CreateMergeRequest(f.project, &gitlab.CreateMergeRequestOptions{
		Title:        &title,
		SourceBranch: &branch,
		TargetBranch: &base,
		Description:  &body,
	}, gitlab.WithContext(ctx))
	if err != nil {
		return "", err
	}
	return mr.WebURL, nil
}

// decodeFileContent returns file's content as raw bytes - GitLab's default GetFile encoding is
// base64 (file.Encoding is "base64" in every observed real response), but decoding only when the
// API actually says so avoids silently mangling content on the day that default ever changes.
func decodeFileContent(file *gitlab.File) ([]byte, error) {
	if file.Encoding != "base64" {
		return []byte(file.Content), nil
	}
	return base64.StdEncoding.DecodeString(file.Content)
}
