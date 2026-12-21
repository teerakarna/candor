package gitops

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testOlderTag = "v0.9.0"
	testLaterTag = "v1.3.0"
	testVersion  = "1.5.0"
)

func allow(context.Context) (bool, error)  { return true, nil }
func refuse(context.Context) (bool, error) { return false, nil }

func TestOpen_BudgetIsChargedOnlyForANewPullRequest(t *testing.T) {
	fix := Fix{Repository: testRepository, NewTag: testNewTag}
	for name, tt := range map[string]struct {
		fix     Fix
		allowed bool
		charged int
		wantErr error
	}{
		"new":                    {fix, true, 1, nil},
		"refused":                {fix, false, 1, ErrNotAllowed},
		"already at the new tag": {Fix{Repository: testRepository, NewTag: testCurrentTag}, true, 0, ErrNothingToPropose},
		"downgrade":              {Fix{Repository: testRepository, NewTag: testOlderTag}, true, 0, ErrNothingToPropose},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeGitHub{t: t, baseSHA: testBaseSHA}
			srv := httptest.NewServer(fake.handler())
			defer srv.Close()
			charged := 0
			spend := func(context.Context) (bool, error) { charged++; return tt.allowed, nil }
			_, _, err := (&GitHubOpener{BaseURL: srv.URL + "/"}).Open(t.Context(), "test-token", testRepo(), tt.fix, testFindingForPR(), spend)
			if !errors.Is(err, tt.wantErr) || charged != tt.charged {
				t.Errorf("err = %v, charged %d, want %v, %d", err, charged, tt.wantErr, tt.charged)
			}
			if tt.wantErr != nil && fake.gotBranchRef != "" {
				t.Errorf("created branch %q", fake.gotBranchRef)
			}
		})
	}
}

// Findings share a branch, and so a pull request, only for the same change to the same file.
func TestBranchName(t *testing.T) {
	fix := Fix{Repository: testRepository, CurrentTag: testCurrentTag, NewTag: testNewTag}
	base := branchName(testRepo(), fix)
	otherPath := testRepo()
	otherPath.Path = "other.yaml"
	otherTag := fix
	otherTag.NewTag = testLaterTag
	movedOn := fix
	movedOn.CurrentTag = "v1.1.0"
	if got := branchName(testRepo(), movedOn); got != base {
		t.Errorf("another current tag gives another branch, %q and %q", got, base)
	}
	for name, got := range map[string]string{"path": branchName(otherPath, fix), "tag": branchName(testRepo(), otherTag)} {
		if got == base {
			t.Errorf("a different %s gives the same branch %q", name, got)
		}
	}
}

func TestPatchTag(t *testing.T) {
	for name, tt := range map[string]struct {
		file, newTag, wantCurrent, wantFile string
		wantErr                             error
	}{
		"reads the current tag": {testOlderTag, testNewTag, testOlderTag, testNewTag, nil},
		"already there":         {testNewTag, testNewTag, "", "", ErrNothingToPropose},
		"later in the file":     {testVersion, "1.4.2", "", "", ErrNothingToPropose},
		"unquoted number":       {"1.10", "1.10", "1.1", `"1.10"`, nil},
		"empty":                 {`""`, testNewTag, "", `"` + testNewTag + `"`, nil},
		"yaml null":             {"~", testNewTag, "", testNewTag, nil},
		"pinned by digest":      {"v1.0.0@sha256:abc", testNewTag, "", "", ErrUnpatchable},
		"not a tag":             {`"v1 closes #3"`, testNewTag, "", "", ErrUnpatchable},
	} {
		t.Run(name, func(t *testing.T) {
			out, fix, err := patchTag([]byte("image:\n  tag: "+tt.file+"\n"), testRepo(), Fix{Repository: testRepository, NewTag: tt.newTag})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && (fix.CurrentTag != tt.wantCurrent || !strings.Contains(string(out), "tag: "+tt.wantFile+"\n")) {
				t.Errorf("current = %q, file = %q", fix.CurrentTag, out)
			}
		})
	}
}

func TestCompareTags(t *testing.T) {
	for _, tt := range []struct {
		a, b  string
		order int
		known bool
	}{
		{testVersion, "1.4.2", 1, true},
		{"v1.9.0", "1.10.0", -1, true},
		{"1.25.3-alpine", "1.25.4-alpine", -1, true},
		{"2026.12.01", "2026.12.1", 0, false},
		{"1.5.0-rc1", testVersion, 0, false},
		{"1.25.4", "1.25", 0, false},
		{"2024.01.15", "1.5.0", 0, false},
		{"2024.01.15", "2023.12.31", 1, true},
		{"latest", "1.0.0", 0, false},
		{"20261201", "20251201", 0, false},
		{"1a2b3c4", "0a2b3c4", 0, false},
	} {
		if order, known := compareTags(tt.a, tt.b); order != tt.order || known != tt.known {
			t.Errorf("compareTags(%q, %q) = %d, %v, want %d, %v", tt.a, tt.b, order, known, tt.order, tt.known)
		}
	}
}

// The branch of a failed attempt can hold more than Candor wrote.
func TestOpen_ExistingBranch(t *testing.T) {
	for name, tt := range map[string]struct {
		onBranch, wantOnBranch string
		wantErr                error
	}{
		"not updated yet":     {testCurrentTag, testNewTag, nil},
		"already updated":     {testNewTag, testNewTag, nil},
		"moved on by someone": {testLaterTag, testLaterTag, ErrNothingToPropose},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &fakeGitHub{t: t, baseSHA: testBaseSHA, branchYAML: strings.Replace(originalYAML, testCurrentTag, tt.onBranch, 1)}
			srv := httptest.NewServer(fake.handler())
			defer srv.Close()
			fix := Fix{Repository: testRepository, NewTag: testNewTag}
			_, _, err := (&GitHubOpener{BaseURL: srv.URL + "/"}).Open(t.Context(), "test-token", testRepo(), fix, testFindingForPR(), refuse)
			if !errors.Is(err, tt.wantErr) || !strings.Contains(fake.branchYAML, "tag: "+tt.wantOnBranch) {
				t.Errorf("err = %v, branch file = %q", err, fake.branchYAML)
			}
			if opened := fake.gotPRHead != ""; opened != (tt.wantErr == nil) {
				t.Errorf("pull request opened = %v", opened)
			}
		})
	}
}
