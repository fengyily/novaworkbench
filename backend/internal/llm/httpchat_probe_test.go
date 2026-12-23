package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// jsonServer serves a fixed status + body for every request.
func jsonServer(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

// asChannelError extracts the typed error, failing the test when the channel
// returned something else.
func asChannelError(t *testing.T, err error) *ChannelError {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got success")
	}
	var ce *ChannelError
	if !errors.As(err, &ce) {
		t.Fatalf("error is not a *ChannelError: %T %v", err, err)
	}
	return ce
}

// TestProbeChannelSuccess pins the happy path: one real chat completion, the
// reply / usage come back, and the latency is measured.
func TestProbeChannelSuccess(t *testing.T) {
	srv := jsonServer(200, `{"choices":[{"message":{"content":"OK"}}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`)
	defer srv.Close()

	res, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
	if err != nil {
		t.Fatalf("ProbeChannel: %v", err)
	}
	if res.Reply != "OK" {
		t.Errorf("reply = %q, want %q", res.Reply, "OK")
	}
	if res.Latency <= 0 {
		t.Errorf("latency = %v, want > 0", res.Latency)
	}
	if res.Usage == nil {
		t.Fatal("usage = nil, want the upstream usage object")
	}
	if res.Usage.PromptTokens != 11 || res.Usage.CompletionTokens != 2 || res.Usage.Model != "m" {
		t.Errorf("usage = %+v, want {11 2 m}", *res.Usage)
	}
}

// TestProbeChannelSendsRealChatRequest pins that the probe goes through
// chatCompletion's real request shape (POST {base}/chat/completions, bearer
// auth, model, capped max_tokens) instead of a /v1/models probe.
func TestProbeChannelSendsRealChatRequest(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
	}))
	defer srv.Close()

	if _, err := ProbeChannel(srv.URL+"/v1", "secret", "deepseek-chat", 3*time.Second); err != nil {
		t.Fatalf("ProbeChannel: %v", err)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q, want /v1/chat/completions", gotPath)
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("authorization = %q, want Bearer secret", gotAuth)
	}
	for _, want := range []string{`"model":"deepseek-chat"`, `"max_tokens":64`, `"content":"ping"`} {
		if !strings.Contains(gotBody, want) {
			t.Errorf("request body %q missing %q", gotBody, want)
		}
	}
}

// TestChannelErrorKinds pins the classification the settings page's 测试连接
// relies on to tell the user WHAT is wrong.
func TestChannelErrorKinds(t *testing.T) {
	t.Run("401 is a status error", func(t *testing.T) {
		srv := jsonServer(401, `{"error":"unauthorized"}`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "bad", "m", 3*time.Second)
		ce := asChannelError(t, err)
		if ce.Kind != KindStatus || ce.StatusCode != 401 {
			t.Errorf("kind=%q status=%d, want status/401", ce.Kind, ce.StatusCode)
		}
	})

	t.Run("404 is a status error", func(t *testing.T) {
		srv := jsonServer(404, `{"error":"model not found"}`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "nope", 3*time.Second)
		ce := asChannelError(t, err)
		if ce.Kind != KindStatus || ce.StatusCode != 404 {
			t.Errorf("kind=%q status=%d, want status/404", ce.Kind, ce.StatusCode)
		}
	})

	t.Run("a closed port is a connect error", func(t *testing.T) {
		srv := jsonServer(200, `{}`)
		url := srv.URL
		srv.Close()
		_, err := ProbeChannel(url, "k", "m", 3*time.Second)
		ce := asChannelError(t, err)
		if ce.Kind != KindConnect {
			t.Errorf("kind = %q, want connect (%v)", ce.Kind, err)
		}
	})

	t.Run("a slow body is a timeout", func(t *testing.T) {
		// slowJSONServer (httpchat_test.go) flushes the headers first, so the
		// deadline fires while reading the body — the production failure mode.
		srv := slowJSONServer(300*time.Millisecond, "OK")
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 50*time.Millisecond)
		ce := asChannelError(t, err)
		if ce.Kind != KindTimeout {
			t.Errorf("kind = %q, want timeout (%v)", ce.Kind, err)
		}
	})

	t.Run("a slow header is a timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(300 * time.Millisecond)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
		}))
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 50*time.Millisecond)
		ce := asChannelError(t, err)
		if ce.Kind != KindTimeout {
			t.Errorf("kind = %q, want timeout (%v)", ce.Kind, err)
		}
	})

	t.Run("no choices is empty", func(t *testing.T) {
		srv := jsonServer(200, `{"choices":[]}`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		if ce := asChannelError(t, err); ce.Kind != KindEmpty {
			t.Errorf("kind = %q, want empty", ce.Kind)
		}
	})

	t.Run("empty content is empty", func(t *testing.T) {
		srv := jsonServer(200, `{"choices":[{"message":{"content":""}}]}`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		if ce := asChannelError(t, err); ce.Kind != KindEmpty {
			t.Errorf("kind = %q, want empty", ce.Kind)
		}
	})

	t.Run("a non-JSON body is a decode error", func(t *testing.T) {
		srv := jsonServer(200, `not json at all`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		if ce := asChannelError(t, err); ce.Kind != KindDecode {
			t.Errorf("kind = %q, want decode", ce.Kind)
		}
	})

	t.Run("salvaged reasoning content is NOT an error", func(t *testing.T) {
		// salvageMarkdownFromReasoning only accepts a trace that ends in a
		// structured markdown answer (transition marker + heading + list).
		const reasoningTrace = "The probe asked for one word, so the answer is trivial.\n\n" +
			"Final Answer:\n" +
			"# OK\n\n" +
			"- probe answered"
		body, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"content": "", "reasoning_content": reasoningTrace},
			}},
		})
		srv := jsonServer(200, string(body))
		defer srv.Close()
		res, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		if err != nil {
			t.Fatalf("ProbeChannel: %v", err)
		}
		if !strings.Contains(res.Reply, "# OK") {
			t.Errorf("reply = %q, want the salvaged reasoning markdown", res.Reply)
		}
	})
}

// TestChannelErrorMessagesUnchanged pins the error strings to what the channel
// produced BEFORE the typed wrapper existed. This is load-bearing:
// handler/wizard_coding_plan.go's isRetryableSplitErr decides whether to retry
// step extraction by substring-matching "context deadline exceeded",
// "status 5", "empty response", "eof", … — changing any of these strings
// silently changes that retry policy.
func TestChannelErrorMessagesUnchanged(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		srv := jsonServer(503, "  upstream exploded  ")
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		want := "llm http: status 503: upstream exploded"
		if got := err.Error(); got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})

	t.Run("request failed", func(t *testing.T) {
		srv := jsonServer(200, `{}`)
		url := srv.URL
		srv.Close()
		_, err := ProbeChannel(url, "k", "m", 3*time.Second)
		if got := err.Error(); !strings.HasPrefix(got, "llm http: request failed: ") {
			t.Errorf("error = %q, want prefix %q", got, "llm http: request failed: ")
		}
	})

	t.Run("read response", func(t *testing.T) {
		srv := slowJSONServer(300*time.Millisecond, "OK")
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 50*time.Millisecond)
		got := err.Error()
		if !strings.HasPrefix(got, "llm http: read response: ") {
			t.Errorf("error = %q, want prefix %q", got, "llm http: read response: ")
		}
		if !strings.Contains(got, "deadline exceeded") {
			t.Errorf("error = %q, want it to mention the deadline", got)
		}
	})

	t.Run("decode response", func(t *testing.T) {
		srv := jsonServer(200, `not json`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		if got := err.Error(); !strings.HasPrefix(got, "llm http: decode response: ") {
			t.Errorf("error = %q, want prefix %q", got, "llm http: decode response: ")
		}
	})

	t.Run("empty: no choices", func(t *testing.T) {
		srv := jsonServer(200, `{"choices":[]}`)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		want := `llm http: empty response (no choices, body={"choices":[]})`
		if got := err.Error(); got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})

	t.Run("empty: empty content", func(t *testing.T) {
		raw := `{"choices":[{"message":{"content":""}}]}`
		srv := jsonServer(200, raw)
		defer srv.Close()
		_, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
		want := fmt.Sprintf("llm http: empty response (model returned empty content; "+
			"if using a reasoning model like DeepSeek-R1, switch to a non-reasoning model — "+
			"raw body=%s)", raw)
		if got := err.Error(); got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})
}

// TestChannelErrorUnwrap pins that the underlying error stays reachable, so
// errors.Is / errors.As on transport errors keep working through the wrapper.
func TestChannelErrorUnwrap(t *testing.T) {
	srv := jsonServer(200, `{}`)
	url := srv.URL
	srv.Close()
	_, err := ProbeChannel(url, "k", "m", 3*time.Second)
	ce := asChannelError(t, err)
	if ce.Unwrap() == nil {
		t.Fatal("Unwrap() = nil, want the transport error")
	}
	if !strings.Contains(ce.Err.Error(), "connection refused") {
		t.Errorf("underlying error = %v, want a connection-refused error", ce.Err)
	}
}

// TestChannelErrorCarriesEffectiveURL pins that a failure knows WHICH url was
// called. The base URL the operator configured plus the path the client
// appended is the difference between "the gateway mis-routed this one request"
// (retry it) and "the configured path is wrong" (fix the setting) — and only
// the error itself carries that fact.
func TestChannelErrorCarriesEffectiveURL(t *testing.T) {
	srv := jsonServer(404, "<html>404 Not Found</html>")
	defer srv.Close()

	_, err := ProbeChannel(srv.URL+"/v1", "k", "m", 3*time.Second)
	ce := asChannelError(t, err)
	want := srv.URL + "/v1/chat/completions"
	if ce.URL != want {
		t.Errorf("URL = %q, want %q", ce.URL, want)
	}
}

// TestIsTransientChannelError pins the retry policy of the direct channel.
//
// 404 is the load-bearing case: a gateway's edge can answer 404 for a request
// it mis-routed, and that one response must not kill the whole operation.
// A 401/403 (the key is wrong) and a 400 (the request is wrong) are NOT
// transient — retrying them cannot change the outcome.
func TestIsTransientChannelError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"404 mis-routed edge", newChannelError(KindStatus, 404, "", nil, "x"), true},
		{"429 rate limited", newChannelError(KindStatus, 429, "", nil, "x"), true},
		{"500 upstream error", newChannelError(KindStatus, 500, "", nil, "x"), true},
		{"502 bad gateway", newChannelError(KindStatus, 502, "", nil, "x"), true},
		{"503 unavailable", newChannelError(KindStatus, 503, "", nil, "x"), true},
		{"504 gateway timeout", newChannelError(KindStatus, 504, "", nil, "x"), true},
		{"401 bad key", newChannelError(KindStatus, 401, "", nil, "x"), false},
		{"403 forbidden", newChannelError(KindStatus, 403, "", nil, "x"), false},
		{"400 bad request", newChannelError(KindStatus, 400, "", nil, "x"), false},
		{"timeout", newChannelError(KindTimeout, 0, "", nil, "x"), true},
		{"connect failure", newChannelError(KindConnect, 0, "", nil, "x"), true},
		{"empty answer", newChannelError(KindEmpty, 0, "", nil, "x"), true},
		{"decode failure", newChannelError(KindDecode, 0, "", nil, "x"), false},
		{"not a channel error", errors.New("llm not configured: base_url and api_key required"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransientChannelError(tc.err); got != tc.want {
				t.Errorf("IsTransientChannelError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestDescribeChannelError pins the operator-facing rendering of a channel
// failure: the status and the URL that was called, and NOT the upstream body.
// A gateway's error page (nginx's default 404 HTML, for instance) is noise
// that buries the one fact the reader needs.
func TestDescribeChannelError(t *testing.T) {
	srv := jsonServer(404, "<html><head><title>404 Not Found</title></head><body><center>nginx</center></body></html>")
	defer srv.Close()

	_, err := ProbeChannel(srv.URL+"/v1", "k", "m", 3*time.Second)
	got := DescribeChannelError(err)
	if !strings.Contains(got, "404") {
		t.Errorf("description = %q, want it to name the status", got)
	}
	if !strings.Contains(got, srv.URL+"/v1/chat/completions") {
		t.Errorf("description = %q, want it to name the URL that was called", got)
	}
	if strings.Contains(got, "nginx") || strings.Contains(got, "<html>") {
		t.Errorf("description = %q, want the upstream body dropped", got)
	}
}

// TestProbeChannelRetriesTransientFailure pins the probe's single retry.
//
// The probe's verdict is persisted as the channel's verified fingerprint, so
// letting one mis-routed edge response condemn a healthy configuration would
// make the settings badge lie about a channel that works.
func TestProbeChannelRetriesTransientFailure(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html><head><title>404 Not Found</title></head></html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"}}]}`))
	}))
	defer srv.Close()

	res, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second)
	if err != nil {
		t.Fatalf("ProbeChannel: %v", err)
	}
	if res.Reply != "OK" {
		t.Errorf("reply = %q, want %q", res.Reply, "OK")
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("upstream calls = %d, want 2 (one 404, then one success)", got)
	}
}

// TestProbeChannelDoesNotRetryConfigError pins the other half: a rejected key
// is not transient, so the probe spends one request on it, not two.
func TestProbeChannelDoesNotRetryConfigError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer srv.Close()

	if _, err := ProbeChannel(srv.URL, "k", "m", 3*time.Second); err == nil {
		t.Fatal("ProbeChannel succeeded, want the 401 to surface")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("upstream calls = %d, want 1 (a 401 is not transient)", got)
	}
}
