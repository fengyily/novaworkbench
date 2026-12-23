package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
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
// The probe is not a business call: it records no token usage.
func ProbeChannel(baseURL, apiKey, model string, timeout time.Duration) (*ProbeResult, error) {
	start := time.Now()
	out, usage, err := chatCompletion(baseURL, apiKey, model, probeSystemPrompt, "ping", 64, timeout)
	if err != nil {
		return nil, err
	}
	return &ProbeResult{
		Reply:   out,
		Usage:   usage,
		Latency: time.Since(start),
	}, nil
}
