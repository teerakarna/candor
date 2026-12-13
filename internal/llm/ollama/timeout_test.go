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

package ollama

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/teerakarna/candor/internal/llm"
)

// The other side of issue #201: a self-hosted model bills nothing, so a time limit that runs out
// is no answer, wherever it runs out, and is never counted against the Finding. Compare
// internal/llm/anthropic, where a timeout after the request was sent is an unusable answer.

// hangingServer accepts the request and then, depending on partial, either says nothing or sends
// a success status and the start of a body, until the test ends.
func hangingServer(t *testing.T, partial bool) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if partial {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"`))
			w.(http.Flusher).Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func timeoutTestRequest() llm.Request {
	return llm.Request{Provider: testProvider, Kind: testKind, Name: testName}
}

func TestEnrich_TimeoutWaitingForTheAnswerIsNotAnUnusableAnswer(t *testing.T) {
	srv := hangingServer(t, false)
	c := newTimeoutClient(srv.URL, &http.Client{Timeout: 200 * time.Millisecond})

	_, err := c.Enrich(context.Background(), timeoutTestRequest())

	if err == nil {
		t.Fatal("Enrich returned no error from a server that never answers")
	}
	if llm.IsUnusableAnswer(err) {
		t.Errorf("error = %v, want a plain error: a model that is loading or busy is an outage, and nothing is billed", err)
	}
	if llm.IsNotBilled(err) {
		t.Errorf("error = %v, want the budget unit kept: the model may have been working on it", err)
	}
}

func TestEnrich_TimeoutWhileReadingTheAnswerIsNotAnUnusableAnswer(t *testing.T) {
	srv := hangingServer(t, true)
	c := newTimeoutClient(srv.URL, &http.Client{Timeout: 200 * time.Millisecond})

	_, err := c.Enrich(context.Background(), timeoutTestRequest())

	if err == nil {
		t.Fatal("Enrich returned no error from a server that stops part way through its reply")
	}
	if llm.IsUnusableAnswer(err) {
		t.Errorf("error = %v, want a plain error: nothing is billed for a reply that was not finished", err)
	}
}

func TestEnrich_RequestThatNeverArrivedIsNotAnUnusableAnswer(t *testing.T) {
	// A port that was open a moment ago and now refuses connections.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	c := newTimeoutClient("http://"+addr, &http.Client{Timeout: 200 * time.Millisecond})

	_, err = c.Enrich(context.Background(), timeoutTestRequest())

	if err == nil {
		t.Fatal("Enrich returned no error with nothing listening")
	}
	if llm.IsUnusableAnswer(err) {
		t.Errorf("error = %v, want a plain error: nothing was sent, so nothing was billed", err)
	}
	if !llm.IsNotBilled(err) {
		t.Errorf("error = %v, want it marked as not billed, so the budget unit is given back", err)
	}
}

func TestEnrich_TimeoutBeforeTheRequestIsSentIsNotAnUnusableAnswer(t *testing.T) {
	// A listener that never accepts: the connection sits in the backlog, or is never completed,
	// and the request is not written before the time limit.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	stall := &http.Client{
		Timeout: 200 * time.Millisecond,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
	}
	c := newTimeoutClient("http://"+ln.Addr().String(), stall)

	_, err = c.Enrich(context.Background(), timeoutTestRequest())

	if err == nil {
		t.Fatal("Enrich returned no error with a connection that never opens")
	}
	if llm.IsUnusableAnswer(err) {
		t.Errorf("error = %v, want a plain error: the time limit ran out before anything was sent", err)
	}
	if !llm.IsNotBilled(err) {
		t.Errorf("error = %v, want it marked as not billed, so the budget unit is given back", err)
	}
}

func TestEnrich_CallerCancellingIsNotAnUnusableAnswer(t *testing.T) {
	srv := hangingServer(t, false)
	c := newTimeoutClient(srv.URL, &http.Client{Timeout: 5 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	_, err := c.Enrich(ctx, timeoutTestRequest())

	if err == nil {
		t.Fatal("Enrich returned no error after its context ended")
	}
	if llm.IsUnusableAnswer(err) {
		t.Errorf("error = %v, want a plain error: the caller stopped the call, the client's time limit did not run out", err)
	}
}

func newTimeoutClient(url string, hc *http.Client) *Client {
	return New(url, WithHTTPClient(hc))
}

// droppingServer reads the request and then closes the connection without a response, the way a
// load balancer drops an idle connection.
func droppingServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEnrich_ConnectionDroppedAfterSendIsAPlainError(t *testing.T) {
	srv := droppingServer(t)
	c := newTimeoutClient(srv.URL, &http.Client{Timeout: 5 * time.Second})

	_, err := c.Enrich(context.Background(), timeoutTestRequest())

	if err == nil {
		t.Fatal("Enrich returned no error from a server that drops the connection")
	}
	if llm.IsUnusableAnswer(err) || llm.IsNotBilled(err) {
		t.Errorf("error = %v, want a plain error: not counted against the Finding, and the budget unit is kept", err)
	}
}

func TestEnrich_OllamaErrorIsNotBilledAndAProxyErrorIsUnknown(t *testing.T) {
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"server busy, please try again"}`))
	}))
	defer ollamaSrv.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte("<html>504 Gateway Time-out</html>"))
	}))
	defer proxy.Close()

	_, err := newTimeoutClient(ollamaSrv.URL, http.DefaultClient).Enrich(context.Background(), timeoutTestRequest())
	if !llm.IsNotBilled(err) || llm.IsUnusableAnswer(err) {
		t.Errorf("Ollama's own 503: error = %v, want it marked as not billed", err)
	}

	_, err = newTimeoutClient(proxy.URL, http.DefaultClient).Enrich(context.Background(), timeoutTestRequest())
	if err == nil || llm.IsNotBilled(err) || llm.IsUnusableAnswer(err) {
		t.Errorf("proxy's 504 page: error = %v, want a plain error: the client cannot tell whether the model was working on it", err)
	}
}
