package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// ChannelErrorKind classifies a failure of the direct HTTP LLM channel
// (OpenAI-compatible POST {base_url}/chat/completions).
//
// The channel used to surface only fmt.Errorf strings, which forced callers
// that need to tell failure modes apart — most importantly the settings page's
// "测试连接" button — to substring-match error text. ChannelError carries the
// classification as data while Error() keeps returning the EXACT same string
// as before, so existing substring consumers (e.g. isRetryableSplitErr in
// handler/wizard_coding_plan.go, which matches "context deadline exceeded",
// "status 5", "empty response") keep behaving identically.
type ChannelErrorKind string

const (
	KindConnect ChannelErrorKind = "connect" // TCP / DNS / TLS failure reaching the endpoint
	KindTimeout ChannelErrorKind = "timeout" // the caller-supplied timeout elapsed
	KindStatus  ChannelErrorKind = "status"  // reached the endpoint, but it answered non-200
	KindDecode  ChannelErrorKind = "decode"  // 200, but the body is not a chat completion
	KindEmpty   ChannelErrorKind = "empty"   // 200, but no choices / empty content that could not be salvaged
)

// ChannelError is the typed error returned by chatCompletion for every
// post-construction failure (transport, timeout, status, decode, empty).
//
// msg is the fully formatted message built at construction time with the same
// fmt verbs as before the typed wrapper existed; Error() returns it verbatim.
type ChannelError struct {
	Kind       ChannelErrorKind
	StatusCode int    // only set for KindStatus
	Body       string // response body excerpt (truncated), only for KindStatus / KindEmpty
	Err        error  // underlying error, may be nil
	msg        string
	// URL is the effective request URL of the failed call — the base URL the
	// operator configured plus the path the client appended. It never carries
	// credentials (the API key travels in the Authorization header, never in
	// the URL).
	//
	// It exists so a failure can be told apart from a mistake: "404 on
	// https://host/v1/chat/completions" is a different problem from "404 on
	// https://host/chat/completions", and only the first one is worth a retry.
	URL string
}

func (e *ChannelError) Error() string { return e.msg }

func (e *ChannelError) Unwrap() error { return e.Err }

// newChannelError builds a ChannelError whose message is format(args...).
func newChannelError(kind ChannelErrorKind, statusCode int, body string, err error, format string, args ...any) *ChannelError {
	return &ChannelError{
		Kind:       kind,
		StatusCode: statusCode,
		Body:       body,
		Err:        err,
		msg:        fmt.Sprintf(format, args...),
	}
}

// withURL stamps the effective request URL onto a channel error. It is a
// no-op for errors that are not channel errors.
func withURL(err error, url string) error {
	var ce *ChannelError
	if errors.As(err, &ce) {
		ce.URL = url
	}
	return err
}

// transientStatuses are the HTTP statuses the direct channel may answer with
// on a request that is worth sending again.
//
// 404 is in the list on purpose, even though it looks terminal. A gateway's
// edge can answer 404 for a request it mis-routed — observed in production:
// api.minimax.cn returned nginx's default 404 page for
// /v1/chat/completions, and the very same client reached the same URL
// successfully a minute later. The path was right; that one response was
// not. Treating 404 as terminal let a single upstream hiccup collapse a
// whole implementation plan into one coarse sub-task.
//
// A genuinely wrong Base URL also answers 404, but that costs almost nothing:
// the 404 comes back immediately, so the retries finish in seconds and the
// final message still names the URL that was called.
var transientStatuses = map[int]bool{
	http.StatusRequestTimeout:      true, // 408
	http.StatusTooManyRequests:     true, // 429 — rate limited
	http.StatusNotFound:            true, // 404 — see above
	http.StatusInternalServerError: true, // 500
	http.StatusBadGateway:          true, // 502
	http.StatusServiceUnavailable:  true, // 503
	http.StatusGatewayTimeout:      true, // 504
}

// IsTransientChannelError reports whether a direct-channel failure is worth
// retrying: a timeout, a connection failure, an empty-but-retryable answer,
// or a transient upstream status.
//
// Configuration errors ("llm not configured: base_url and api_key required")
// are NOT transient — they cannot fix themselves, and retrying them only
// burns the caller's time budget. Errors that never went through the channel
// (no *ChannelError) are likewise treated as terminal.
func IsTransientChannelError(err error) bool {
	var ce *ChannelError
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Kind {
	case KindTimeout, KindConnect:
		return true
	case KindStatus:
		return transientStatuses[ce.StatusCode]
	case KindEmpty:
		// An empty answer from a reasoning model is often a one-off: the
		// chain-of-thought ate the output budget. The retry has always been
		// part of this path; keep it.
		return true
	default:
		return false
	}
}

// DescribeChannelError renders a direct-channel failure as one short sentence
// for the job log / UI.
//
// It deliberately does NOT echo the upstream body: a gateway's error page
// (nginx's default 404 HTML, for instance) is noise that buries the one fact
// the reader needs — which URL failed, and with what status.
func DescribeChannelError(err error) string {
	if err == nil {
		return "未知错误"
	}
	var ce *ChannelError
	if !errors.As(err, &ce) {
		return err.Error()
	}
	switch ce.Kind {
	case KindStatus:
		if ce.URL != "" {
			return fmt.Sprintf("上游返回 HTTP %d（请求地址 %s）", ce.StatusCode, ce.URL)
		}
		return fmt.Sprintf("上游返回 HTTP %d", ce.StatusCode)
	case KindTimeout:
		return "上游响应超时（时限内没有返回完整结果）"
	case KindConnect:
		if ce.Err != nil {
			return "无法连接上游：" + ce.Err.Error()
		}
		return "无法连接上游"
	case KindDecode:
		return "上游响应不是合法的对话结果"
	case KindEmpty:
		return "上游返回了空结果（模型可能只输出了思考过程）"
	default:
		return ce.Error()
	}
}

// isChannelTimeout reports whether err is a timeout rather than a plain
// connectivity failure. http.Client.Do wraps transport errors in *url.Error,
// which unwraps to both context.DeadlineExceeded and the net.Error interface,
// so both checks are needed.
func isChannelTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// ProbeResult is the outcome of one successful connectivity probe.
type ProbeResult struct {
	Reply   string
	Usage   *Usage
	Latency time.Duration
}

// probeSystemPrompt asks for the smallest possible answer so the probe costs
// (almost) nothing while still exercising the real request shape.
const probeSystemPrompt = "You are a connectivity probe. Reply with the single word OK."

// probeRetryDelay is the pause before the probe's single retry. Short enough
// that the settings button stays responsive, long enough that a struggling
// gateway is not hit twice within the same millisecond.
const probeRetryDelay = 500 * time.Millisecond

// ProbeChannel verifies that the direct HTTP LLM channel is usable by making
// ONE real chat completion through chatCompletion — the exact code path every
// business call takes. It deliberately does NOT hit GET /v1/models: a gateway
// can list models while chat is broken (or the other way round), and only a
// chat request proves the configured model name is accepted.
//
// timeout bounds the whole request; the caller picks it (the settings page
// uses a fixed 20s). On failure the error is returned unwrapped — callers use
// errors.As to obtain the *ChannelError.
//
// A transient failure is retried ONCE. The probe is the operator's "is my
// config OK?" button, and its verdict is persisted as the channel's verified
// fingerprint — so letting a single mis-routed edge response (the 404 that
// api.minimax.cn returned for a request it answered fine a minute later)
// condemn a healthy configuration would make the badge lie. A configuration
// error (401/403/400) is never retried: it cannot fix itself.
//
// The probe is not a business call: it records no token usage.
func ProbeChannel(baseURL, apiKey, model string, timeout time.Duration) (*ProbeResult, error) {
	start := time.Now()
	out, usage, err := chatCompletion(baseURL, apiKey, model, probeSystemPrompt, "ping", 64, timeout)
	if err != nil && IsTransientChannelError(err) {
		// One retry, short backoff: the probe must stay snappy, and a second
		// attempt is enough to tell a transient blip from a real outage.
		time.Sleep(probeRetryDelay)
		out, usage, err = chatCompletion(baseURL, apiKey, model, probeSystemPrompt, "ping", 64, timeout)
	}
	if err != nil {
		return nil, err
	}
	return &ProbeResult{
		Reply:   out,
		Usage:   usage,
		Latency: time.Since(start),
	}, nil
}
