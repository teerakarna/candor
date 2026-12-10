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

package controller

import (
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/teerakarna/candor/internal/llm"
)

func TestToHypotheses(t *testing.T) {
	const firstThree = "a,b,c"
	h := func(cause string, conf float64, action string) llm.Hypothesis {
		return llm.Hypothesis{Cause: cause, Confidence: conf, Rationale: "r", RecommendedAction: action}
	}
	tests := []struct {
		name       string
		in         []llm.Hypothesis
		wantCauses string
	}{
		{"empty", nil, ""},
		{"all valid, within cap", []llm.Hypothesis{h("a", 0.9, "Notify"), h("b", 0, "Notify"), h("c", 1, "Notify")}, firstThree},
		{"over cap keeps the first three", []llm.Hypothesis{h("a", 0.9, ""), h("b", 0.5, ""), h("c", 0.3, ""), h("d", 0.1, "")}, firstThree},
		{"invalid lower entries dropped, cap applies to what is kept",
			[]llm.Hypothesis{h("a", 0.8, ""), h("neg", -0.1, ""), h("b", 0.4, ""), h("big", 85, ""), h("c", 0.2, ""), h("d", 0.1, "")}, firstThree},
		// tryProposePullRequest reads Hypotheses[0] alone, so a lower ProposePullRequest must never
		// move up into that slot when the model's own first choice is dropped.
		{"invalid first entry keeps nothing",
			[]llm.Hypothesis{h("top", 90, "Notify"), h("second", 0.3, "ProposePullRequest"), h("third", 0.2, "Notify")}, ""},
		{"NaN is invalid", []llm.Hypothesis{h("a", 0.5, ""), h("nan", math.NaN(), "")}, "a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := toHypotheses(tt.in)
			causes := make([]string, 0, len(out))
			for _, o := range out {
				causes = append(causes, o.Cause)
				if o.Confidence < 0 || o.Confidence > 100 {
					t.Errorf("%s: confidence %d outside the CRD's 0-100", o.Cause, o.Confidence)
				}
			}
			if got := strings.Join(causes, ","); got != tt.wantCauses {
				t.Errorf("causes = %q, want %q", got, tt.wantCauses)
			}
		})
	}
}

func TestTruncateText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"empty", "", 8, ""},
		{"under the limit", "short", 8, "short"},
		{"exactly the limit", "12345678", 8, "12345678"},
		{"over the limit", "123456789", 8, "12345..."},
		// "é" is two bytes. A cut at byte 5 would land inside the third one, so it backs off to 4.
		{"does not split a character", "ééééé", 8, "éé..."},
		{"limit smaller than the suffix", "abcdef", 2, "ab"},
		{"zero limit", "abcdef", 0, ""},
		// Continuation bytes only, so there is no character start to back off to.
		{"invalid UTF-8 is not discarded wholesale", strings.Repeat("\x80", 20), 10, strings.Repeat("\x80", 4) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateText(tt.in, tt.max)
			if got != tt.want {
				t.Errorf("truncateText(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
			}
			if len(got) > tt.max {
				t.Errorf("result is %d bytes, over the limit of %d", len(got), tt.max)
			}
			if utf8.ValidString(tt.in) && !utf8.ValidString(got) {
				t.Errorf("result %q is not valid UTF-8", got)
			}
		})
	}
}

func TestToHypothesesBoundsText(t *testing.T) {
	if _, truncated := toHypotheses([]llm.Hypothesis{{Cause: "c", Confidence: 0.5, Rationale: "r"}}); truncated {
		t.Error("text within the limits was reported as cut")
	}
	out, truncated := toHypotheses([]llm.Hypothesis{{
		Cause:      strings.Repeat("c", llm.MaxCauseBytes*4),
		Confidence: 0.5,
		Rationale:  strings.Repeat("r", llm.MaxRationaleBytes*4),
	}})
	if len(out) != 1 {
		t.Fatalf("kept %d hypotheses, want 1", len(out))
	}
	if !truncated {
		t.Error("cut text was not reported")
	}
	if got := len(out[0].Cause); got != llm.MaxCauseBytes {
		t.Errorf("cause is %d bytes, want %d", got, llm.MaxCauseBytes)
	}
	if got := len(out[0].Rationale); got != llm.MaxRationaleBytes {
		t.Errorf("rationale is %d bytes, want %d", got, llm.MaxRationaleBytes)
	}
	if !strings.HasSuffix(out[0].Cause, truncatedSuffix) || !strings.HasSuffix(out[0].Rationale, truncatedSuffix) {
		t.Errorf("cut text is not marked with %q", truncatedSuffix)
	}
}
