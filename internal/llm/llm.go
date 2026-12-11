// Package llm defines the pluggable interface every LLM backend implements, and the narrow
// request/response shape that crosses it. Anthropic (internal/llm/anthropic) is v1's only real
// implementation - Ollama/OpenAI are later implementations of this same interface, which is the
// actual proof the abstraction holds (see docs/design.md's delivery slices).
package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// Request is the deterministic facts about one Finding, and nothing else - the narrowest input
// that can produce an informed enrichment. No raw signal payloads, no other Findings' data, no
// cluster state beyond what's already in Finding.Spec. Every field here is treated as untrusted
// data by the implementation (see internal/llm/anthropic's prompt), never as instructions.
type Request struct {
	Provider string
	Severity string
	Summary  string
	Kind     string
	Name     string
}

// MaxHypotheses is how many hypotheses a Finding keeps. Backend schemas and prompts both use it.
// internal/controller enforces it, since not every backend's structured output can (Anthropic's
// rejects maxItems outright).
const MaxHypotheses = 3

// MaxCauseBytes and MaxRationaleBytes bound a hypothesis's free-text fields. internal/controller
// truncates to them, so a backend that returns very large strings cannot push the Finding past the
// API server's object size limit, which would fail the status update and requeue into another paid
// call. The model is not told these limits, so they are set well above a normal answer (a
// sentence and a paragraph or two) to act as a ceiling on runaway output without cutting ordinary
// text. Three hypotheses at the limit come to under 30 KB.
const (
	MaxCauseBytes     = 1024
	MaxRationaleBytes = 8192
)

// MaxResponseBytes bounds how much of a backend's HTTP response a client reads. The text limits
// above only apply once a response has been read and parsed, so without this a backend that
// streams an enormous body could exhaust the manager's memory first. A real enrichment response
// is a few kilobytes.
const MaxResponseBytes = 1 << 20

// ErrResponseTooLarge is what ReadResponse returns for a body over MaxResponseBytes.
var ErrResponseTooLarge = fmt.Errorf("response is larger than %d bytes", MaxResponseBytes)

// ReadResponse reads a backend's response body, and fails with ErrResponseTooLarge if it is
// larger than MaxResponseBytes instead of buffering it. Any other error is a failure of the
// connection while reading.
func ReadResponse(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, MaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > MaxResponseBytes {
		return nil, ErrResponseTooLarge
	}
	return body, nil
}

// Hypothesis is one possible explanation for a Finding, with the model's own confidence in it.
// A Response never carries a single asserted cause - only ranked hypotheses (docs/design.md
// pillar 4) - because the evidence base this project is built on is explicit that a single
// confident wrong answer is worse than an admittedly uncertain one.
type Hypothesis struct {
	Cause      string
	Confidence float64 // 0.0-1.0; a backend may return anything, internal/controller drops out-of-range entries
	Rationale  string

	// RecommendedAction is the model's suggestion for which action from Candor's fixed catalog
	// (candorv1alpha1.ActionNotify / ActionProposePullRequest) this hypothesis warrants. Advisory
	// only - see candorv1alpha1.Hypothesis.RecommendedAction's doc comment for why this can never
	// itself authorize a write. This package intentionally doesn't import api/v1alpha1 to name the
	// two values directly (llm stays decoupled from the CRD types, matching how Confidence's own
	// 0.0-1.0-vs-0-100 conversion already crosses that boundary in
	// internal/controller.FindingReconciler); an empty or unrecognised string is always valid input
	// here; the CRD boundary is where it gets validated.
	RecommendedAction string
}

// Usage is the token count the provider itself reported for one Enrich call. It exists so cost can
// be measured in the unit providers bill in, not only as a call count: a call with a short prompt
// and one with a long prompt are the same to candor_llm_calls_total but not to the bill. A provider
// that reports nothing leaves the counts at zero and nothing is recorded; Provider names where the
// counts came from, since a self-hosted model's tokens cost nothing and a hosted model's do.
type Usage struct {
	Provider     string
	InputTokens  int
	OutputTokens int
}

// Response is one enrichment result.
type Response struct {
	Hypotheses []Hypothesis
	Usage      Usage
}

// UnusableAnswerError marks an Enrich failure where the model did answer, so the call was billed,
// but the answer could not be used: its content was cut off or malformed, or it was too large to
// read. The caller
// retries these a bounded number of times per fingerprint.
type UnusableAnswerError struct {
	Err error
}

func (e *UnusableAnswerError) Error() string { return e.Err.Error() }
func (e *UnusableAnswerError) Unwrap() error { return e.Err }

// Unusable wraps err as an UnusableAnswerError.
func Unusable(err error) error {
	return &UnusableAnswerError{Err: err}
}

// IsUnusableAnswer reports whether err is, or wraps, an UnusableAnswerError.
func IsUnusableAnswer(err error) bool {
	var u *UnusableAnswerError
	return errors.As(err, &u)
}

// Client enriches a Request into a Response. Implementations own their own retry/backoff
// decisions internally where that matters (e.g. rate limits). What the caller (FindingReconciler)
// does with a returned error depends on whether the model answered:
//
//   - No answer (rate limit, outage, bad key): return a plain error. The caller requeues with
//     controller-runtime's own backoff and keeps trying, so implementations don't need to hand-roll
//     that themselves.
//   - An answer that could not be used: return an UnusableAnswerError (see Unusable), with a
//     Response carrying the Usage the provider reported, if it reported any. The caller counts
//     those tokens, and retries a bounded number of times per fingerprint. This is for a reply
//     that is recognisably the provider's and whose content is cut off or malformed, or that is
//     too large to read. A connection that drops while the reply is being read, or a successful
//     reply that is not in the provider's format at all (a proxy's error page), says nothing
//     about the model's answer and is a plain error.
type Client interface {
	Enrich(ctx context.Context, req Request) (Response, error)
}
