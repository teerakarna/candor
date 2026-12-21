package gitops

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	candorv1alpha1 "github.com/teerakarna/candor/api/v1alpha1"
)

const (
	originalYAML   = "image:\n  repository: ghcr.io/foo/bar\n  tag: v1.0.0\n"
	testBaseBranch = "main"
	testBaseSHA    = "base-commit-sha"
	testRepository = "ghcr.io/foo/bar"
	testCurrentTag = "v1.0.0"
	testNewTag     = "v1.2.0"
	testPRURL      = "https://github.com/acme/gitops/pull/42"
)

// fakeGitHub stands in for the real GitHub REST API, returning just enough of each real response
// shape for go-github to parse - the same "fake but interface-real" posture
// internal/llm/anthropic's tests use against a real httptest.Server, so GitHubOpener's actual HTTP
// call sequence is exercised for real without ever reaching the live API in CI.
type fakeGitHub struct {
	t              *testing.T
	baseSHA        string
	gotBranchRef   string
	gotUpdatedYAML string
	gotPRHead      string
	gotPRBase      string

	// branchYAML is the file on the fix branch, or "" while there is no such branch. Like the real
	// API, an update has to name the SHA of the file it replaces.
	branchYAML string
	// pulls is the JSON list of existing pull requests, "[]" if empty.
	pulls string
	// failPR makes creating the pull request fail.
	failPR bool
}

func fileSHA(content string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(content)))[:12] }

func (f *fakeGitHub) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/ref/heads/candor/") && f.branchYAML == "":
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, `{"message":"Not Found"}`)

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/repos/acme/gitops"):
			_, _ = fmt.Fprint(w, `{"owner":{"login":"acme-renamed"}}`)

		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			// The real filter matches nothing under an owner's old name.
			if !strings.HasPrefix(r.URL.Query().Get("head"), "acme-renamed:candor/") {
				_, _ = fmt.Fprint(w, "[]")
				return
			}
			_, _ = fmt.Fprint(w, cmp.Or(f.pulls, "[]"))

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/git/ref/heads/"):
			_, _ = fmt.Fprintf(w, `{"ref":"refs/heads/main","object":{"sha":%q,"type":"commit"}}`, f.baseSHA)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git/refs"):
			var body struct{ Ref, SHA string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.gotBranchRef = body.Ref
			f.branchYAML = originalYAML
			_, _ = fmt.Fprintf(w, `{"ref":%q,"object":{"sha":%q,"type":"commit"}}`, body.Ref, body.SHA)

		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/contents/"):
			yaml := originalYAML
			if strings.HasPrefix(r.URL.Query().Get("ref"), "candor/") {
				yaml = f.branchYAML
			}
			content := base64.StdEncoding.EncodeToString([]byte(yaml))
			_, _ = fmt.Fprintf(w, `{"type":"file","encoding":"base64","content":%q,"sha":%q,"path":"values.yaml"}`, content, fileSHA(yaml))

		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/contents/"):
			var body struct {
				Content []byte `json:"content"`
				Branch  string `json:"branch"`
				SHA     string `json:"sha"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.SHA != fileSHA(f.branchYAML) {
				w.WriteHeader(http.StatusConflict)
				_, _ = fmt.Fprint(w, `{"message":"values.yaml does not match"}`)
				return
			}
			f.branchYAML = string(body.Content)
			f.gotUpdatedYAML = string(body.Content)
			_, _ = fmt.Fprint(w, `{"content":{"sha":"new-file-sha"},"commit":{"sha":"new-commit-sha"}}`)

		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			if f.failPR {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			var body struct{ Head, Base string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.gotPRHead, f.gotPRBase = body.Head, body.Base
			_, _ = fmt.Fprintf(w, `{"number":42,"html_url":%q}`, testPRURL)

		default:
			f.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func testRepo() *candorv1alpha1.GitOpsRepo {
	return &candorv1alpha1.GitOpsRepo{
		Owner: "acme", Repo: "gitops", BaseBranch: testBaseBranch,
		Path: "values.yaml", YAMLPath: "image.tag",
	}
}

func testFindingForPR() *candorv1alpha1.Finding {
	return &candorv1alpha1.Finding{
		Name: "trivy-abc123", Namespace: "team-a",
		Spec: candorv1alpha1.FindingSpec{Summary: "3 critical vulnerabilities in ghcr.io/foo/bar:v1.0.0"},
		Status: candorv1alpha1.FindingStatus{
			Fingerprint: "0123456789abcdef",
			Hypotheses: []candorv1alpha1.Hypothesis{
				{Cause: "outdated base image", Confidence: 80, Rationale: "fix is in a newer tag", RecommendedAction: candorv1alpha1.ActionProposePullRequest},
			},
		},
	}
}

func TestGitHubOpener_Open_OpensExpectedPullRequest(t *testing.T) {
	fake := &fakeGitHub{t: t, baseSHA: testBaseSHA}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	opener := &GitHubOpener{BaseURL: srv.URL + "/"}
	fix := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}

	url, _, err := opener.Open(t.Context(), "test-token", testRepo(), fix, testFindingForPR(), allow)
	if err != nil {
		t.Fatal(err)
	}

	if url != testPRURL {
		t.Errorf("Open() url = %q, want the created PR's html_url", url)
	}
	if want := "refs/heads/" + branchName(testRepo(), fix); fake.gotBranchRef != want {
		t.Errorf("branch ref created = %q, want %q", fake.gotBranchRef, want)
	}
	if !strings.Contains(fake.gotUpdatedYAML, "tag: v1.2.0") {
		t.Errorf("updated file content = %q, want it to contain the new tag", fake.gotUpdatedYAML)
	}
	if !strings.Contains(fake.gotUpdatedYAML, "repository: ghcr.io/foo/bar") {
		t.Errorf("updated file content lost an unrelated field: %q", fake.gotUpdatedYAML)
	}
	if fake.gotPRHead != strings.TrimPrefix(fake.gotBranchRef, "refs/heads/") {
		t.Errorf("PR head = %q, want it to match the branch just created (%q)", fake.gotPRHead, fake.gotBranchRef)
	}
	if fake.gotPRBase != testBaseBranch {
		t.Errorf("PR base = %q, want %q", fake.gotPRBase, testBaseBranch)
	}
}

func TestGitHubOpener_Open_DefaultsBaseBranchToMain(t *testing.T) {
	fake := &fakeGitHub{t: t, baseSHA: testBaseSHA}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	opener := &GitHubOpener{BaseURL: srv.URL + "/"}
	repo := testRepo()
	repo.BaseBranch = "" // unset - GitOpsRepo.BaseBranch's kubebuilder default only applies via the API server, not a plain Go struct in tests

	if _, _, err := opener.Open(t.Context(), "test-token", repo, Fix{Repository: "r", CurrentTag: "v1", NewTag: "v2"}, testFindingForPR(), allow); err != nil {
		t.Fatal(err)
	}
	if fake.gotPRBase != testBaseBranch {
		t.Errorf("PR base = %q, want the hardcoded fallback %q", fake.gotPRBase, testBaseBranch)
	}
}

// TestGitHubOpener_Open_UsesRepoHost is the regression test for a real finding from
// /code-review medium: Open only ever consulted GitHubOpener.BaseURL (a test-only field), never
// GitOpsRepo.Host, so a GitHub Enterprise repo's Host setting silently did nothing despite the
// field's own doc comment promising it. The opener here has BaseURL left unset entirely - proving
// the fake server is reached only because repo.Host was honored, not the test-only field.
func TestGitHubOpener_Open_UsesRepoHost(t *testing.T) {
	fake := &fakeGitHub{t: t, baseSHA: testBaseSHA}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	opener := &GitHubOpener{}
	repo := testRepo()
	repo.Host = srv.URL + "/"
	fix := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}

	url, _, err := opener.Open(t.Context(), "test-token", repo, fix, testFindingForPR(), allow)
	if err != nil {
		t.Fatal(err)
	}
	if url != testPRURL {
		t.Errorf("Open() url = %q, want the created PR's html_url", url)
	}
}

// TestGitHubOpener_Open_HostGetsEnterpriseAPIPrefix is the regression test for a real finding from
// a second /code-review medium pass: repo.Host was applied straight to client.BaseURL via a raw
// url.Parse, bypassing go-github's WithEnterpriseURLs/NewEnterpriseClient normalization that
// appends "/api/v3/" - GitHub Enterprise's REST API 406s on every call without it. A plain
// fakeGitHub.handler() test can't catch this (it matches request paths with strings.Contains,
// which is satisfied with or without the prefix); this asserts the prefix is actually there.
func TestGitHubOpener_Open_HostGetsEnterpriseAPIPrefix(t *testing.T) {
	var gotPath string
	fake := &fakeGitHub{t: t, baseSHA: testBaseSHA}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		fake.handler()(w, r)
	}))
	defer srv.Close()

	opener := &GitHubOpener{}
	repo := testRepo()
	repo.Host = srv.URL
	fix := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}

	if _, _, err := opener.Open(t.Context(), "test-token", repo, fix, testFindingForPR(), allow); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(gotPath, "/api/v3/") {
		t.Errorf("last request path = %q, want it prefixed with /api/v3/ - GitHub Enterprise's REST API otherwise returns 406 for every call", gotPath)
	}
}

// An attempt that failed after updating the file is continued: the file on the branch no longer has
// the version it has on the base branch, and the budget was already charged.
func TestGitHubOpener_Open_ContinuesFailedAttempt(t *testing.T) {
	fake := &fakeGitHub{t: t, baseSHA: testBaseSHA, failPR: true}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	opener := &GitHubOpener{BaseURL: srv.URL + "/"}
	fix := Fix{Repository: testRepository, NewTag: testNewTag}
	if _, _, err := opener.Open(t.Context(), "test-token", testRepo(), fix, testFindingForPR(), allow); err == nil {
		t.Fatal("expected the first attempt to fail")
	}
	fake.failPR = false
	url, _, err := opener.Open(t.Context(), "test-token", testRepo(), fix, testFindingForPR(), refuse)
	if err != nil || url != testPRURL {
		t.Fatalf("second attempt = %q, %v, want the pull request", url, err)
	}
}

func TestGitHubOpener_Open_ExistingPullRequests(t *testing.T) {
	fix := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}
	branch := branchName(testRepo(), fix)
	const entry = `[{"state":%q,"html_url":"https://example.com/old","head":{"ref":%q,"repo":{"id":%d}},"base":{"repo":{"id":1}}}]`
	for name, tt := range map[string]struct {
		pulls, wantURL string
		wantErr        error
	}{
		"open is reused":          {fmt.Sprintf(entry, "open", branch, 1), "https://example.com/old", nil},
		"closed is not repeated":  {fmt.Sprintf(entry, "closed", branch, 1), "", ErrNothingToPropose},
		"a fork's is ignored":     {fmt.Sprintf(entry, "open", branch, 2), testPRURL, nil},
		"another's is ignored":    {fmt.Sprintf(entry, "open", "feature", 1), testPRURL, nil},
		"a deleted fork's is too": {`[{"state":"open","head":{"ref":"` + branch + `","repo":null},"base":{"repo":{"id":1}}}]`, testPRURL, nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeGitHub{t: t, baseSHA: testBaseSHA, pulls: tt.pulls}
			srv := httptest.NewServer(fake.handler())
			defer srv.Close()
			url, created, err := (&GitHubOpener{BaseURL: srv.URL + "/"}).Open(t.Context(), "test-token", testRepo(), fix, testFindingForPR(), allow)
			if created != (url == testPRURL) {
				t.Errorf("created = %v for %q", created, url)
			}
			if url != tt.wantURL || !errors.Is(err, tt.wantErr) {
				t.Errorf("Open() = %q, %v, want %q, %v", url, err, tt.wantURL, tt.wantErr)
			}
		})
	}
}

func TestGitHubOpener_Open_UnpatchableFile_CreatesNoBranch(t *testing.T) {
	fake := &fakeGitHub{t: t, baseSHA: testBaseSHA}
	srv := httptest.NewServer(fake.handler())
	defer srv.Close()

	repo := testRepo()
	repo.YAMLPath = "image.missing"
	fix := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}

	if _, _, err := (&GitHubOpener{BaseURL: srv.URL + "/"}).Open(t.Context(), "test-token", repo, fix, testFindingForPR(), allow); err == nil {
		t.Fatal("expected an error for a path the file does not have")
	}
	if fake.gotBranchRef != "" {
		t.Errorf("created branch %q for a file that could not be patched", fake.gotBranchRef)
	}
}
