package service

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// probeServer is a fake OpenAI-compatible gateway. It records how many
// requests it received so a test can assert that NO request was made.
type probeServer struct {
	*httptest.Server
	hits     atomic.Int32
	lastAuth string
	lastBody string
}

func newProbeServer(status int, body string) *probeServer {
	ps := &probeServer{}
	ps.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ps.hits.Add(1)
		ps.lastAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		ps.lastBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	return ps
}

const okBody = `{"choices":[{"message":{"content":"OK"}}],"usage":{"prompt_tokens":9,"completion_tokens":1}}`

func asLLMTestError(t *testing.T, err error) *LLMTestError {
	t.Helper()
	var te *LLMTestError
	if !errors.As(err, &te) {
		t.Fatalf("error is not a *LLMTestError: %T %v", err, err)
	}
	return te
}

func seedLLM(t *testing.T, svc *SettingService, baseURL, apiKey, model string) {
	t.Helper()
	if err := svc.SetLLMConfig(baseURL, apiKey, model); err != nil {
		t.Fatalf("SetLLMConfig: %v", err)
	}
}

// TestTestLLMChannelSuccess pins the happy path: a real chat request reaches
// the configured gateway, the result is persisted, and the channel reads as
// verified for exactly this config.
func TestTestLLMChannelSuccess(t *testing.T) {
	srv := newProbeServer(200, okBody)
	defer srv.Close()

	svc := NewSettingService(newTestDB(t))
	seedLLM(t, svc, srv.URL, "sk-stored", "deepseek-chat")

	res, err := svc.TestLLMChannel("", "", "")
	if err != nil {
		t.Fatalf("TestLLMChannel: %v", err)
	}
	if !res.OK {
		t.Fatalf("OK = false, want true (message=%q)", res.Message)
	}
	if res.Message != "OK" {
		t.Errorf("message = %q, want the reply sample %q", res.Message, "OK")
	}
	if res.Model != "deepseek-chat" || res.BaseURL != srv.URL {
		t.Errorf("model/base_url = %q/%q, want deepseek-chat/%s", res.Model, res.BaseURL, srv.URL)
	}
	if res.Usage == nil || res.Usage.PromptTokens != 9 {
		t.Errorf("usage = %+v, want prompt_tokens=9", res.Usage)
	}
	if res.Fingerprint != LLMFingerprint(srv.URL, "sk-stored", "deepseek-chat") {
		t.Errorf("fingerprint = %q, want the config digest", res.Fingerprint)
	}
	if srv.hits.Load() != 1 {
		t.Errorf("upstream hits = %d, want 1", srv.hits.Load())
	}
	if srv.lastAuth != "Bearer sk-stored" {
		t.Errorf("authorization = %q, want the stored key", srv.lastAuth)
	}

	// Persisted, and verified for the current config.
	last, err := svc.LastLLMTest()
	if err != nil || last == nil {
		t.Fatalf("LastLLMTest = %v, %v; want a stored result", last, err)
	}
	if !last.OK {
		t.Error("stored result is not OK")
	}
	verified, _, err := svc.LLMVerified()
	if err != nil || !verified {
		t.Errorf("LLMVerified = %v, %v; want true, nil", verified, err)
	}
}

// TestTestLLMChannelOverrides pins the "test unsaved form values" contract:
// an empty override falls back to the stored value (an empty API key means
// "use the stored secret" — but ONLY for the stored endpoint), a non-empty one
// wins.
func TestTestLLMChannelOverrides(t *testing.T) {
	srv := newProbeServer(200, okBody)
	defer srv.Close()

	svc := NewSettingService(newTestDB(t))
	seedLLM(t, svc, "https://stored.invalid/v1", "sk-stored", "stored-model")

	// A DIFFERENT base URL with no typed key must not receive the stored
	// secret — the request is refused before any network call.
	_, err := svc.TestLLMChannel(srv.URL, "", "override-model")
	if te := asLLMTestError(t, err); te.Code != "LLM_API_KEY_REQUIRED" {
		t.Errorf("code = %q, want LLM_API_KEY_REQUIRED", te.Code)
	}
	if srv.hits.Load() != 0 {
		t.Errorf("upstream hits = %d, want 0 (the stored key must never leave for an unsaved address)", srv.hits.Load())
	}

	// An explicit API key override wins over the stored secret.
	res, err := svc.TestLLMChannel(srv.URL, "sk-typed", "override-model")
	if err != nil {
		t.Fatalf("TestLLMChannel (key override): %v", err)
	}
	if res.Model != "override-model" {
		t.Errorf("model = %q, want override-model", res.Model)
	}
	if res.BaseURL != srv.URL {
		t.Errorf("base_url = %q, want the override %q", res.BaseURL, srv.URL)
	}
	if srv.lastAuth != "Bearer sk-typed" {
		t.Errorf("authorization = %q, want the typed key", srv.lastAuth)
	}
	if !strings.Contains(srv.lastBody, `"model":"override-model"`) {
		t.Errorf("request body %q missing the overridden model", srv.lastBody)
	}

	// With no overrides at all the STORED base URL is used — here it is
	// unreachable, which proves the fallback happened (and the fingerprint
	// matches the stored config, not the one just tested).
	if _, err := svc.TestLLMChannel("", "", ""); err == nil {
		t.Fatal("expected a failure against the unreachable stored base URL")
	}
}

// TestTestLLMChannelStoredKeyEndpoint pins that the stored secret may only
// travel to the endpoint it was saved for: the same endpoint spelled slightly
// differently (trailing slash, host case) is fine, anything else needs a
// typed key, and a non-http(s) base URL is rejected outright.
func TestTestLLMChannelStoredKeyEndpoint(t *testing.T) {
	srv := newProbeServer(200, okBody)
	defer srv.Close()

	t.Run("same endpoint may use the stored key", func(t *testing.T) {
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, srv.URL, "sk-stored", "m")
		if _, err := svc.TestLLMChannel(srv.URL+"/", "", ""); err != nil {
			t.Fatalf("TestLLMChannel: %v", err)
		}
		if srv.lastAuth != "Bearer sk-stored" {
			t.Errorf("authorization = %q, want the stored key", srv.lastAuth)
		}
	})

	t.Run("different endpoint without a typed key is refused", func(t *testing.T) {
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, srv.URL, "sk-stored", "m")
		before := srv.hits.Load()
		_, err := svc.TestLLMChannel(srv.URL+"/attacker", "", "")
		if te := asLLMTestError(t, err); te.Code != "LLM_API_KEY_REQUIRED" {
			t.Errorf("code = %q, want LLM_API_KEY_REQUIRED", te.Code)
		}
		if srv.hits.Load() != before {
			t.Error("a request was made to the overridden endpoint")
		}
		if last, _ := svc.LastLLMTest(); last != nil {
			t.Errorf("LastLLMTest = %+v, want nil (a refused probe writes nothing)", last)
		}
	})

	t.Run("non-http base url is rejected", func(t *testing.T) {
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, srv.URL, "sk-stored", "m")
		for _, bad := range []string{"file:///etc/passwd", "not a url", "ftp://example.com/v1"} {
			_, err := svc.TestLLMChannel(bad, "sk-typed", "")
			if te := asLLMTestError(t, err); te.Code != "LLM_INVALID_BASE_URL" {
				t.Errorf("base_url %q: code = %q, want LLM_INVALID_BASE_URL", bad, te.Code)
			}
		}
	})
}

// TestTestLLMChannelIncompleteConfig pins that an incomplete config fails
// fast WITHOUT touching the network.
func TestTestLLMChannelIncompleteConfig(t *testing.T) {
	srv := newProbeServer(200, okBody)
	defer srv.Close()

	t.Run("missing api key", func(t *testing.T) {
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, srv.URL, "", "m")
		_, err := svc.TestLLMChannel("", "", "")
		if te := asLLMTestError(t, err); te.Code != "LLM_CONFIG_INCOMPLETE" {
			t.Errorf("code = %q, want LLM_CONFIG_INCOMPLETE", te.Code)
		}
		if srv.hits.Load() != 0 {
			t.Errorf("upstream hits = %d, want 0 (no request may be made)", srv.hits.Load())
		}
	})

	t.Run("missing base url", func(t *testing.T) {
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, "", "sk", "m")
		_, err := svc.TestLLMChannel("", "", "")
		if te := asLLMTestError(t, err); te.Code != "LLM_CONFIG_INCOMPLETE" {
			t.Errorf("code = %q, want LLM_CONFIG_INCOMPLETE", te.Code)
		}
		if srv.hits.Load() != 0 {
			t.Errorf("upstream hits = %d, want 0 (no request may be made)", srv.hits.Load())
		}
	})

	t.Run("an incomplete config writes no test result", func(t *testing.T) {
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, srv.URL, "", "m")
		if _, err := svc.TestLLMChannel("", "", ""); err == nil {
			t.Fatal("expected LLM_CONFIG_INCOMPLETE")
		}
		last, err := svc.LastLLMTest()
		if err != nil || last != nil {
			t.Errorf("LastLLMTest = %v, %v; want nil, nil", last, err)
		}
	})
}

// TestTestLLMChannelFailureCodes pins the code/suggestion mapping the settings
// page renders, and that a FAILED probe is persisted too (so the UI can show
// "测试失败" instead of pretending nothing happened).
func TestTestLLMChannelFailureCodes(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantCode string
	}{
		{"401", 401, `{"error":"unauthorized"}`, "LLM_TOKEN_INVALID"},
		{"403", 403, `{"error":"forbidden"}`, "LLM_TOKEN_INVALID"},
		{"404", 404, `{"error":"model not found"}`, "LLM_MODEL_NOT_FOUND"},
		{"500", 500, `{"error":"boom"}`, "LLM_PROBE_FAILED"},
		{"empty choices", 200, `{"choices":[]}`, "LLM_EMPTY_RESPONSE"},
		{"empty content", 200, `{"choices":[{"message":{"content":""}}]}`, "LLM_EMPTY_RESPONSE"},
		{"not json", 200, `nope`, "LLM_EMPTY_RESPONSE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newProbeServer(tc.status, tc.body)
			defer srv.Close()
			svc := NewSettingService(newTestDB(t))
			seedLLM(t, svc, srv.URL, "sk", "m")

			_, err := svc.TestLLMChannel("", "", "")
			te := asLLMTestError(t, err)
			if te.Code != tc.wantCode {
				t.Errorf("code = %q, want %q (message=%q)", te.Code, tc.wantCode, te.Message)
			}
			if !strings.HasPrefix(te.Error(), tc.wantCode+": ") {
				t.Errorf("Error() = %q, want the %q prefix", te.Error(), tc.wantCode+": ")
			}

			last, lerr := svc.LastLLMTest()
			if lerr != nil || last == nil {
				t.Fatalf("LastLLMTest = %v, %v; want the failed result to be persisted", last, lerr)
			}
			if last.OK {
				t.Error("stored result says OK after a failure")
			}
			if last.Message != te.Message {
				t.Errorf("stored message = %q, want %q", last.Message, te.Message)
			}
			verified, _, verr := svc.LLMVerified()
			if verr != nil || verified {
				t.Errorf("LLMVerified = %v, %v; want false after a failed probe", verified, verr)
			}
		})
	}

	t.Run("unreachable endpoint", func(t *testing.T) {
		srv := newProbeServer(200, okBody)
		url := srv.URL
		srv.Close()
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, url, "sk", "m")
		_, err := svc.TestLLMChannel("", "", "")
		if te := asLLMTestError(t, err); te.Code != "LLM_CONNECT_FAILED" {
			t.Errorf("code = %q, want LLM_CONNECT_FAILED", te.Code)
		}
	})

	t.Run("empty model name is called out", func(t *testing.T) {
		srv := newProbeServer(404, `{"error":"not found"}`)
		defer srv.Close()
		svc := NewSettingService(newTestDB(t))
		seedLLM(t, svc, srv.URL, "sk", "")
		_, err := svc.TestLLMChannel("", "", "")
		te := asLLMTestError(t, err)
		if !strings.Contains(te.Message, "模型名为空") {
			t.Errorf("message = %q, want it to mention the empty model name", te.Message)
		}
	})
}

// TestLLMVerifiedFollowsConfig pins the state machine: a passing test stays
// valid only while the config is untouched; any edit to base_url / api_key /
// model flips it to "配置已变更，需重新测试" without any extra write.
func TestLLMVerifiedFollowsConfig(t *testing.T) {
	srv := newProbeServer(200, okBody)
	defer srv.Close()

	svc := NewSettingService(newTestDB(t))
	seedLLM(t, svc, srv.URL, "sk", "m")

	if verified, last, _ := svc.LLMVerified(); verified || last != nil {
		t.Fatalf("never tested: verified=%v last=%v, want false / nil", verified, last)
	}

	if _, err := svc.TestLLMChannel("", "", ""); err != nil {
		t.Fatalf("TestLLMChannel: %v", err)
	}
	if verified, _, _ := svc.LLMVerified(); !verified {
		t.Fatal("verified = false right after a passing test")
	}

	if err := svc.SetLLMConfig(srv.URL, "sk", "other-model"); err != nil {
		t.Fatalf("SetLLMConfig: %v", err)
	}
	verified, last, err := svc.LLMVerified()
	if err != nil || verified {
		t.Errorf("verified = %v, %v after a model change; want false", verified, err)
	}
	if last == nil || !last.OK {
		t.Error("the previous passing result must still be readable after a config change")
	}

	// Re-testing with the new config restores the verified state.
	if _, err := svc.TestLLMChannel("", "", ""); err != nil {
		t.Fatalf("TestLLMChannel (re-test): %v", err)
	}
	if verified, _, _ := svc.LLMVerified(); !verified {
		t.Error("verified = false after re-testing the new config")
	}
}

// TestLLMFingerprintHidesSecret pins that the persisted digest leaks nothing.
func TestLLMFingerprintHidesSecret(t *testing.T) {
	const key = "sk-super-secret-value"
	fp := LLMFingerprint("https://api.example.com/v1", key, "m")
	if len(fp) != 16 {
		t.Errorf("fingerprint = %q (%d chars), want 16 hex chars", fp, len(fp))
	}
	if strings.Contains(fp, key) || strings.Contains(fp, "example.com") {
		t.Errorf("fingerprint %q leaks config material", fp)
	}
	if fp != LLMFingerprint("https://api.example.com/v1", key, "m") {
		t.Error("fingerprint is not deterministic")
	}
	if fp == LLMFingerprint("https://api.example.com/v1", key+"x", "m") {
		t.Error("a different api key produced the same fingerprint")
	}
	if fp == LLMFingerprint("https://api.example.com/v1", key, "m2") {
		t.Error("a different model produced the same fingerprint")
	}
}

// TestLLMTestResultStripsUserinfo pins that credentials embedded in the base
// URL are never persisted nor returned.
func TestLLMTestResultStripsUserinfo(t *testing.T) {
	srv := newProbeServer(200, okBody)
	defer srv.Close()

	svc := NewSettingService(newTestDB(t))
	res, err := svc.TestLLMChannel("https://user:pass@127.0.0.1:1/v1", "sk", "m")
	if err == nil {
		t.Fatalf("expected a connect failure against 127.0.0.1:1, got %+v", res)
	}
	_ = srv

	last, lerr := svc.LastLLMTest()
	if lerr != nil || last == nil {
		t.Fatalf("LastLLMTest = %v, %v", last, lerr)
	}
	if strings.Contains(last.BaseURL, "pass") || strings.Contains(last.BaseURL, "user") {
		t.Errorf("stored base_url %q still carries userinfo", last.BaseURL)
	}
	if last.BaseURL != "https://127.0.0.1:1/v1" {
		t.Errorf("stored base_url = %q, want https://127.0.0.1:1/v1", last.BaseURL)
	}

	raw, err := svc.Get(settingLLMTestResult)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if strings.Contains(raw, "pass") || strings.Contains(raw, "sk") {
		t.Errorf("stored JSON %q leaks credentials", raw)
	}
	var decoded LLMTestResult
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("stored value is not valid JSON: %v", err)
	}
}

// TestLLMTestResultRedactsUpstreamBody pins that an upstream error body which
// echoes the API key is never persisted nor returned: it is scrubbed before it
// reaches settings.llm.test_result (and therefore GET /api/settings/llm).
func TestLLMTestResultRedactsUpstreamBody(t *testing.T) {
	const key = "sk-super-secret-value-1234"
	body := `{"error":{"message":"invalid api key: sk-super-secret-value-1234","type":"auth"}}`
	srv := newProbeServer(401, body)
	defer srv.Close()

	svc := NewSettingService(newTestDB(t))
	seedLLM(t, svc, srv.URL, key, "m")

	_, err := svc.TestLLMChannel("", "", "")
	te := asLLMTestError(t, err)
	if strings.Contains(te.Message, key) || strings.Contains(te.Message, "secret-value") {
		t.Errorf("returned message leaks the key: %q", te.Message)
	}

	raw, gerr := svc.Get(settingLLMTestResult)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if strings.Contains(raw, key) || strings.Contains(raw, "secret-value") {
		t.Errorf("stored JSON leaks the key: %q", raw)
	}

	last, lerr := svc.LastLLMTest()
	if lerr != nil || last == nil {
		t.Fatalf("LastLLMTest = %v, %v", last, lerr)
	}
	if strings.Contains(last.Message, key) || strings.Contains(last.Message, "secret-value") {
		t.Errorf("stored message leaks the key: %q", last.Message)
	}
}

// TestLastLLMTestRedactsLegacyRows pins the read-side scrub: a row written
// before redaction existed must not hand a key back through GET.
func TestLastLLMTestRedactsLegacyRows(t *testing.T) {
	svc := NewSettingService(newTestDB(t))
	legacy := `{"ok":false,"at":"2026-01-01T00:00:00Z","fingerprint":"abc","model":"m",` +
		`"base_url":"https://api.example.com/v1","latency_ms":0,` +
		`"message":"upstream said: invalid api key sk-abcdef123456","suggestion":""}`
	if err := svc.Set(settingLLMTestResult, legacy); err != nil {
		t.Fatalf("Set: %v", err)
	}
	last, err := svc.LastLLMTest()
	if err != nil || last == nil {
		t.Fatalf("LastLLMTest = %v, %v", last, err)
	}
	if strings.Contains(last.Message, "sk-abcdef123456") {
		t.Errorf("legacy message still leaks a key: %q", last.Message)
	}
}

// TestRedactLLMSecrets pins the scrubber itself.
func TestRedactLLMSecrets(t *testing.T) {
	cases := []struct{ in, want string }{
		{"invalid api key: sk-abcdef123456", "invalid api key: ***"},
		{`Authorization: Bearer abcdef123456`, `Authorization: Bearer ***`},
		{`{"api_key":"abcdef123456"}`, `{"api_key":"***"}`},
		{`{"api_key": "abcdef123456"}`, `{"api_key": "***"}`},
		{"token=abcdef123456&x=1", "token=***&x=1"},
		{"dial https://user:pass@127.0.0.1:1/v1: refused", "dial https://***@127.0.0.1:1/v1: refused"},
		{"nothing secret here", "nothing secret here"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := redactLLMSecrets(tc.in); got != tc.want {
			t.Errorf("redactLLMSecrets(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// The exact configured secret is masked even when it has no known shape.
	if got := redactLLMSecrets("rejected key Zx9QvLm2Tp", "Zx9QvLm2Tp"); got != "rejected key ***" {
		t.Errorf("exact-secret redaction = %q", got)
	}
	// A short "secret" must not be substituted (it would eat unrelated text).
	if got := redactLLMSecrets("task failed", "sk"); got != "task failed" {
		t.Errorf("short secret was substituted: %q", got)
	}
}

// TestLLMTestError404NamesURLDropsBody pins what the settings page shows for
// a 404. A gateway that answers 404 for a mis-routed request returns nginx's
// default error page; pasting that HTML into the UI hides the one fact that
// matters — the URL that was actually called.
func TestLLMTestError404NamesURLDropsBody(t *testing.T) {
	srv := newProbeServer(404, "<html><head><title>404 Not Found</title></head>"+
		"<body><center><h1>404 Not Found</h1></center><hr><center>nginx</center></body></html>")
	defer srv.Close()
	svc := NewSettingService(newTestDB(t))
	seedLLM(t, svc, srv.URL, "sk", "m")

	_, err := svc.TestLLMChannel("", "", "")
	te := asLLMTestError(t, err)
	if !strings.Contains(te.Message, srv.URL+"/chat/completions") {
		t.Errorf("message = %q, want it to name the URL that was called", te.Message)
	}
	if strings.Contains(te.Message, "nginx") || strings.Contains(te.Message, "<html>") {
		t.Errorf("message = %q, want the upstream error page dropped", te.Message)
	}
}
