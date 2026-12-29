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
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"syscall"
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
	// FixedImage is the image the signal's sender says fixes it, or empty. Untrusted, like Summary.
	FixedImage string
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

// UnusableAnswerError marks an Enrich failure on a call that is billed, or has to be assumed
// billed, without giving an answer that can be used: the model answered and the content was cut
// off or malformed or too large to read, or the client gave up waiting after the request had
// been sent (see LostAfterSend). The caller retries these a bounded number of times per
// fingerprint.
type UnusableAnswerError struct {
	Err error
	// Detail, if set, is the underlying error in full, addresses included. Err is shown on the
	// Finding, so Detail is for the log only and is not part of Error or the wrapped chain.
	Detail error
}

func (e *UnusableAnswerError) Error() string { return e.Err.Error() }
func (e *UnusableAnswerError) Unwrap() error { return e.Err }

// Unusable wraps err as an UnusableAnswerError.
func Unusable(err error) error {
	return &UnusableAnswerError{Err: err}
}

// UnusableWithDetail is Unusable for an error whose text must not be shown as it is: shown is
// what goes on the Finding, detail is kept for the log.
func UnusableWithDetail(shown, detail error) error {
	return &UnusableAnswerError{Err: shown, Detail: detail}
}

// Detail returns the log-only detail of an UnusableAnswerError, or nil.
func Detail(err error) error {
	if u, ok := errors.AsType[*UnusableAnswerError](err); ok {
		return u.Detail
	}
	return nil
}

// IsUnusableAnswer reports whether err is, or wraps, an UnusableAnswerError.
func IsUnusableAnswer(err error) bool {
	var u *UnusableAnswerError
	return errors.As(err, &u)
}

// TrackSent returns a context for one HTTP request, and a function that reports whether that
// request has been written out in full on the connection it last used. It is what tells a
// request the provider received from one it was never sent.
//
// It is a hint, not proof. The transport reports the request as written before its final flush,
// so a small request can be marked sent while still in a buffer, and LostAfterSend rules out the
// errors that come from that. Each time the request is handed a connection (the transport
// retrying on a dead keep-alive connection, or following a redirect) it starts again from not
// sent. Dials are not watched: one can outlive the request that started it.
func TrackSent(ctx context.Context) (context.Context, func() bool) {
	var sent atomic.Bool
	reset := func() { sent.Store(false) }
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { reset() },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			sent.Store(info.Err == nil)
		},
	})
	return traced, sent.Load
}

// LostAfterSend reports whether a transport error on a request means the provider had the whole
// request and the client then got no response: its own time limit ran out, or the connection was
// closed or reset while it waited. sent is what TrackSent reported. ctx is the caller's context:
// if that is what ended (the manager shutting down, or a deadline of the caller's), the answer
// is no. So it is for an error from connecting or from writing, which means the request did not
// get there whatever sent says.
//
// A hosted provider charges for such a request even though the client never sees the answer
// (Anthropic: "If your client disconnects or times out in the middle of a request that was on
// track to succeed, that request is still charged"), so a backend for one returns it as an
// UnusableAnswerError and it is retried within the same limit, not for ever. That the request
// was sent does not prove it was on track to succeed, so a provider that accepts requests and
// then hangs is counted too: the cost of being wrong that way is a Finding that waits a day,
// and the cost of being wrong the other way is an unbounded bill.
func LostAfterSend(ctx context.Context, sent bool, err error) bool {
	if !sent || ctx.Err() != nil {
		return false
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok && (opErr.Op == "dial" || opErr.Op == "write") {
		return false
	}
	return true
}

// TransportFailure describes err, a failed HTTP exchange, in words that are safe to show on a
// Finding: what kind of failure it was, and none of the addresses the error itself carries (the
// request URL, and the local and remote IP and port of the connection).
func TransportFailure(err error) string {
	netErr, isNet := errors.AsType[net.Error](err)
	switch {
	case errors.Is(err, context.DeadlineExceeded), isNet && netErr.Timeout():
		return "the time limit ran out"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "the connection was closed"
	case errors.Is(err, syscall.ECONNRESET):
		return "the connection was reset"
	default:
		return "the connection failed"
	}
}

// Transient reports whether an HTTP status from a provider is one that a later call may not get:
// a rate limit or a fault on the provider's side. Any other error status is the provider turning
// down this request or this key, and will be the same next time.
func Transient(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// NotBilledError marks an Enrich failure on a call that certainly cost nothing and that a later
// call may not repeat: the request never reached the provider, or the provider answered with a
// rate limit or a fault of its own (see Transient). The caller gives back the budget unit it
// counted for the call. An error that is neither this nor an UnusableAnswerError keeps its unit,
// so the budget goes on bounding it. That covers a failure the client cannot read (a proxy's
// error page) and one that will not go away by waiting (a rejected key, a request the provider
// says is invalid), which would otherwise be retried for ever with nothing counting it.
type NotBilledError struct {
	Err error
}

func (e *NotBilledError) Error() string { return e.Err.Error() }
func (e *NotBilledError) Unwrap() error { return e.Err }

// NotBilled wraps err as a NotBilledError.
func NotBilled(err error) error {
	return &NotBilledError{Err: err}
}

// IsNotBilled reports whether err is, or wraps, a NotBilledError.
func IsNotBilled(err error) bool {
	_, ok := errors.AsType[*NotBilledError](err)
	return ok
}

// Client enriches a Request into a Response. Implementations own their own retry/backoff
// decisions internally where that matters (e.g. rate limits). What the caller (FindingReconciler)
// does with a returned error depends on whether the model answered:
//
//   - No answer, certainly no charge, and nothing a later call must repeat (the request was never
//     sent, or the provider itself answered with a rate limit or a fault of its own): return a NotBilledError
//     (see NotBilled). The caller keeps trying, with its own growing delay, so implementations
//     don't need to hand-roll that themselves, and gives the call's budget unit back.
//   - No answer, and either the client cannot tell what happened (a proxy's error page, a reply
//     that is not in the provider's format) or waiting will not change it (a rejected key, an
//     invalid request): return a plain error. The caller keeps trying in the same
//     way, but the call keeps its budget unit.
//   - An answer that could not be used: return an UnusableAnswerError (see Unusable), with a
//     Response carrying the Usage the provider reported, if it reported any. The caller counts
//     those tokens, and retries a bounded number of times per fingerprint. This is for a reply
//     that is recognisably the provider's and whose content is cut off or malformed, or that is
//     too large to read, and, where the provider bills it, for a request that was sent and got
//     no response (LostAfterSend). A successful
//     reply that is not in the provider's format at all (a proxy's error page), says nothing
//     about the model's answer and is a plain error.
type Client interface {
	Enrich(ctx context.Context, req Request) (Response, error)
}
