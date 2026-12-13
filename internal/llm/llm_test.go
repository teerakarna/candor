package llm

import (
	"bytes"
	"context"
	"net/http/httptrace"
	"testing"
)

func TestReadResponse(t *testing.T) {
	atLimit := bytes.Repeat([]byte("a"), MaxResponseBytes)
	got, err := ReadResponse(bytes.NewReader(atLimit))
	if err != nil || len(got) != MaxResponseBytes {
		t.Errorf("a response at the limit: got %d bytes, err %v", len(got), err)
	}

	overLimit := bytes.Repeat([]byte("a"), MaxResponseBytes+1)
	if _, err := ReadResponse(bytes.NewReader(overLimit)); err == nil {
		t.Error("a response over the limit was accepted")
	}
}

func TestTrackSent(t *testing.T) {
	ctx, sent := TrackSent(context.Background())
	trace := httptrace.ContextClientTrace(ctx)
	if sent() {
		t.Fatal("sent before anything was written")
	}

	trace.GetConn("host:443")
	trace.WroteRequest(httptrace.WroteRequestInfo{})
	if !sent() {
		t.Fatal("not sent after the request was written")
	}

	// A dial can outlive the request that started it and report in after the request was
	// written. It must not undo that, so no dial hook may reset the flag (none is registered now,
	// and this fails if one is added).
	if trace.ConnectStart != nil {
		trace.ConnectStart("tcp", "10.0.0.1:443")
	}
	if !sent() {
		t.Fatal("a late dial marked a request that was written as not sent")
	}

	// The transport handing the request a new connection (a retry or a redirect) starts again.
	trace.GetConn("host:443")
	if sent() {
		t.Fatal("still sent after the request was handed a new connection")
	}

	trace.WroteRequest(httptrace.WroteRequestInfo{Err: context.DeadlineExceeded})
	if sent() {
		t.Fatal("sent after a write that failed")
	}
}
