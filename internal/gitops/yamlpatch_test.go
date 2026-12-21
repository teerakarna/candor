package gitops

import (
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v3"
)

func setYAMLPath(data []byte, path, value string) ([]byte, error) {
	out, _, err := replaceYAMLPath(data, path, value)
	return out, err
}

func TestSetYAMLPath_NestedScalar(t *testing.T) {
	input := `# a comment worth preserving
image:
  repository: ghcr.io/foo/bar
  tag: v1.0.0
replicas: 3
`
	out, err := setYAMLPath([]byte(input), "image.tag", "v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	got := string(out)

	if !strings.Contains(got, "tag: v1.2.0") {
		t.Errorf("output missing patched tag:\n%s", got)
	}
	if !strings.Contains(got, "# a comment worth preserving") {
		t.Errorf("output lost the leading comment - patch must preserve formatting:\n%s", got)
	}
	if !strings.Contains(got, "replicas: 3") {
		t.Errorf("output lost an unrelated sibling field:\n%s", got)
	}
	if strings.Contains(got, "v1.0.0") {
		t.Errorf("output still contains the old tag:\n%s", got)
	}
}

func TestSetYAMLPath_TopLevelScalar(t *testing.T) {
	out, err := setYAMLPath([]byte("tag: v1.0.0\n"), "tag", "v2.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "tag: v2.0.0") {
		t.Errorf("output = %s, want tag: v2.0.0", out)
	}
}

func TestSetYAMLPath_MissingSegment_Errors(t *testing.T) {
	_, err := setYAMLPath([]byte("image:\n  repository: foo\n"), "image.tag", "v2.0.0")
	if err == nil {
		t.Fatal("expected an error for a path segment that doesn't exist")
	}
}

func TestSetYAMLPath_NonScalarTarget_Errors(t *testing.T) {
	_, err := setYAMLPath([]byte("image:\n  repository: foo\n  tag: v1\n"), "image", "v2.0.0")
	if err == nil {
		t.Fatal("expected an error when the path resolves to a mapping, not a scalar")
	}
}

func TestSetYAMLPath_EmptyDocument_Errors(t *testing.T) {
	_, err := setYAMLPath([]byte(""), "image.tag", "v2.0.0")
	if err == nil {
		t.Fatal("expected an error for an empty document")
	}
}

// The new value is always a string, whatever type the old one parsed as (issue #217).
func TestSetYAMLPath_NewValueStaysAString(t *testing.T) {
	for _, old := range []string{"1.25", "20240101", "true", "null", "", "!!float 1.25", `"1.25"`, "v1"} {
		for _, value := range []string{"1.25.4", "1.26", "20250101", "null", "yes", "v2"} {
			out, err := setYAMLPath([]byte("tag: "+old+"\n"), "tag", value)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := yaml.Unmarshal(out, &got); err != nil {
				t.Errorf("old %q, new %q: output %q does not parse: %v", old, value, out, err)
			} else if got["tag"] != value {
				t.Errorf("old %q, new %q: output %q reads back as %#v", old, value, out, got["tag"])
			}
		}
	}
}

// Helm and Kustomize read YAML 1.1, where these words are booleans unless quoted.
func TestSetYAMLPath_QuotesOldBooleans(t *testing.T) {
	for _, value := range []string{"yes", "on", "off", "y"} {
		out, err := setYAMLPath([]byte("tag: v1\n"), "tag", value)
		if err != nil {
			t.Fatal(err)
		}
		if want := "tag: \"" + value + "\"\n"; string(out) != want {
			t.Errorf("output = %q, want %q", out, want)
		}
	}
}

func TestSetYAMLPath_KeepsSingleQuotes(t *testing.T) {
	out, err := setYAMLPath([]byte("tag: '1.25'\n"), "tag", "1.26")
	if err != nil {
		t.Fatal(err)
	}
	if want := "tag: '1.26'\n"; string(out) != want {
		t.Errorf("output = %q, want %q", out, want)
	}
}

// Documents other than the patched one are written back byte for byte (issue #220).
func TestSetYAMLPath_KeepsOtherDocuments(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"tag: v1\n---\nkind: Second\n", "tag: v2\n---\nkind: Second\n"},
		{"kind: First\n---\ntag: v1\n---\nkind: Third\n", "kind: First\n---\ntag: v2\n---\nkind: Third\n"},
		{"---\ntag: v1\n", "---\ntag: v2\n"},
		{"tag: v1\n---\n", "tag: v2\n---\n"},
		{"tag: v1\n---\n---\nkind: X\n", "tag: v2\n---\n---\nkind: X\n"},
		{"tag: v1\n---\n# only a comment\n", "tag: v2\n---\n# only a comment\n"},
		{"kind: A\nnote: |\n  ----\n  --- not a marker\n---\ntag: v1\n", "kind: A\nnote: |\n  ----\n  --- not a marker\n---\ntag: v2\n"},
		{"kind:   First   # odd spacing\n---\ntag: v1\n", "kind:   First   # odd spacing\n---\ntag: v2\n"},
		{"kind: ConfigMap\ndata:\n  fmt: |\n    %h %l %u\n---\nimage: x\ntag: v1\n", "kind: ConfigMap\ndata:\n  fmt: |\n    %h %l %u\n---\nimage: x\ntag: v2\n"},
		{"tag: v1\r\n---\r\nkind: X\r\n", "tag: v2\r\n---\r\nkind: X\r\n"},
		{"%YAML 1.1\n---\ntag: v1\n", "%YAML 1.1\n---\ntag: v2\n"},
		{"kind: A\n...\n%YAML 1.1\n---\ntag: v1\n", "kind: A\n...\n%YAML 1.1\n---\ntag: v2\n"},
		{"tag: v1\n...\n%YAML 1.1\n---\nkind: X\n", "tag: v2\n...\n%YAML 1.1\n---\nkind: X\n"},
		{"kind: A\n...\n%TAG !e! tag:example.com,2000:\n---\ntag: !e!x v1\n", "kind: A\n...\n%TAG !e! tag:example.com,2000:\n---\ntag: v2\n"},
		{"tag: v1\n...\n# c\n---\nkind: X\n", "tag: v2\n...\n# c\n---\nkind: X\n"},
		{"kind: A\n---\ntag: v1\n...\n# trailing\n", "kind: A\n---\ntag: v2\n...\n# trailing\n"},
		{"tag: v1\r\n...\r\n# c\r\n---\r\nkind: X\r\n", "tag: v2\r\n...\r\n# c\r\n---\r\nkind: X\r\n"},
	} {
		out, err := setYAMLPath([]byte(tc.in), "tag", "v2")
		if err != nil {
			t.Fatalf("input %q: %v", tc.in, err)
		}
		if string(out) != tc.want {
			t.Errorf("input %q: output = %q, want %q", tc.in, out, tc.want)
		}
	}
}

func TestSetYAMLPath_PathInSeveralDocuments_Errors(t *testing.T) {
	if _, err := setYAMLPath([]byte("tag: v1\n---\ntag: v1\n"), "tag", "v2"); err == nil {
		t.Fatal("expected an error when the path is in more than one document")
	}
}

// A document that does not parse might hold the path too, so the whole patch is refused.
func TestSetYAMLPath_BrokenDocument_Errors(t *testing.T) {
	for _, in := range []string{"key: [unclosed\n", "tag: v1\n---\nkey: [unclosed\n", "tag: v1\n...\ntag: v1\n"} {
		if _, err := setYAMLPath([]byte(in), "tag", "v2"); err == nil || !strings.Contains(err.Error(), "parsing yaml") {
			t.Errorf("input %q: err = %v, want a parse error", in, err)
		}
	}
}

// Only the tag's own bytes change, whatever the file looks like around it.
func TestReplaceYAMLPath_ChangesNothingElse(t *testing.T) {
	const file = `# values

replicas:   3

image:
  repository: ghcr.io/foo/bar
  tag: %s   # keep in step with the chart

env:
- name: A
  value: "x"


list: [ a,b ]
`
	for old, want := range map[string]string{
		testCurrentTag: "v1.2.0", `"v1.0.0"`: `"v1.2.0"`, "'v1.0.0'": "'v1.2.0'", "&t v1.0.0": "&t v1.2.0",
		"!!str v1.0.0": "v1.2.0", `"v1\x2e0"`: `"v1.2.0"`, "'it''s'": "'v1.2.0'",
	} {
		out, err := setYAMLPath([]byte(strings.Replace(file, "%s", old, 1)), "image.tag", "v1.2.0")
		if err != nil {
			t.Errorf("old %s: %v", old, err)
		} else if want := strings.Replace(file, "%s", want, 1); string(out) != want {
			t.Errorf("old %s: output = %s", old, out)
		}
	}

	out, err := setYAMLPath([]byte("\"é\": {name: ü, tag: v1, x: 1}\n"), "é.tag", "v2")
	if want := "\"é\": {name: ü, tag: v2, x: 1}\n"; err != nil || string(out) != want {
		t.Errorf("flow mapping: output = %q, %v, want %q", out, err, want)
	}
}

func TestReplaceYAMLPath_OddPositions(t *testing.T) {
	for in, want := range map[string]string{
		"\uFEFFtag: v1\n":        "\uFEFFtag: v2\n",
		"\uFEFFa: 1\ntag: v1\n":  "\uFEFFa: 1\ntag: v2\n",
		"tag: &a\n  v1\nb: *a\n": "tag: &a\n  v2\nb: *a\n",
		"tag: !!str\n  v1\n":     "tag: v2\n",
	} {
		if out, err := setYAMLPath([]byte(in), "tag", "v2"); err != nil || string(out) != want {
			t.Errorf("input %q: output = %q, %v, want %q", in, out, err, want)
		}
	}
}

func TestReplaceYAMLPath_RefusesWhatItCannotReplaceInPlace(t *testing.T) {
	for _, in := range []string{"tag: |\n  v1\n", "tag: v1\n  more\n"} {
		if out, err := setYAMLPath([]byte(in), "tag", "v2"); err == nil {
			t.Errorf("input %q: output = %q, want an error", in, out)
		}
	}
}
