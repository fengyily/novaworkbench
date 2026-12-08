import { API_BASE, clearToken, getToken } from './client';

// Fetch-based replacement for EventSource that can attach the bearer token
// (EventSource cannot set request headers, so under auth every job stream it
// opened returned 401). Parses `data: <json>\n\n` SSE frames and invokes
// onMessage with the decoded object per event; onError fires once on a non-2xx
// response, a network failure, or the stream ending without the terminal frame.
// A 401 clears the session and bounces to /login like the request<T> wrapper.

export interface EventStream {
  close: () => void;
}

/** Connection state, surfaced only to callers that opt in via `onStatus`. */
export type StreamStatus = 'connecting' | 'open' | 'lost';

export interface EventStreamOptions {
  /**
   * Re-open the stream after a drop instead of firing onError once.
   * Default false — every existing call site keeps its single-shot behaviour.
   */
  retry?: boolean;
  /** Base delay between reconnect attempts (default 2000ms, grows to 15s). */
  retryDelayMs?: number;
  /** Called on every connection-state change (only meaningful with retry). */
  onStatus?: (status: StreamStatus) => void;
}

export function createEventStream(
  path: string,
  onMessage: (data: any) => void,
  onError: () => void,
  options?: EventStreamOptions,
): EventStream {
  const retry = options?.retry ?? false;
  const baseDelay = options?.retryDelayMs ?? 2000;
  const onStatus = options?.onStatus;

  let closed = false;
  let controller = new AbortController();
  let attempt = 0;

  // Accept a relative path (prepends API_BASE) or an absolute URL as-is.
  const url = path.startsWith('http') ? path : `${API_BASE}${path}`;

  const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

  const run = async (): Promise<'done' | 'retry'> => {
    const localController = controller;
    let finished = false;
    const fail = (): 'retry' | 'done' => {
      if (finished) return 'done';
      finished = true;
      return retry && !closed ? 'retry' : 'done';
    };

    // Cache-Control: no-cache prevents intermediate proxies from caching the
    // SSE response; X-Accel-Buffering: no on the response side (see
    // backend/internal/handler/response.go writeSSEHeaders) handles nginx
    // proxy buffering.
    const headers: Record<string, string> = {
      Accept: 'text/event-stream',
      'Cache-Control': 'no-cache',
    };
    const token = getToken();
    if (token) headers['Authorization'] = `Bearer ${token}`;

    onStatus?.('connecting');
    try {
      const res = await fetch(url, { headers, signal: localController.signal });
      if (res.status === 401) {
        clearToken();
        if (location.pathname !== '/login') location.replace('/login');
        return 'done';
      }
      if (!res.ok || !res.body) {
        return fail();
      }
      onStatus?.('open');
      attempt = 0;

      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      for (;;) {
        const { done, value } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        let sep: number;
        while ((sep = buf.indexOf('\n\n')) !== -1) {
          const frame = buf.slice(0, sep);
          buf = buf.slice(sep + 2);
          for (const line of frame.split('\n')) {
            const data = line.startsWith('data:') ? line.slice(5).trim() : line.trim();
            if (!data) continue;
            try {
              onMessage(JSON.parse(data));
            } catch {
              // skip malformed frame
            }
          }
        }
      }
      // Stream ended. If a trailing partial frame remains (the terminating
      // "\n\n" may have been swallowed by an intermediate proxy or a TCP FIN),
      // treat the residual data as a final frame so consumers still see
      // terminal events like job_done. WHATWG EventSource handles this
      // implicitly; this is the standard SSE-client EOF-flush requirement.
      if (!closed && buf.trim().length > 0) {
        for (const line of buf.split('\n')) {
          const data = line.startsWith('data:') ? line.slice(5).trim() : line.trim();
          if (!data) continue;
          try {
            onMessage(JSON.parse(data));
          } catch {
            // malformed frame — skip
          }
        }
      }
      return fail();
    } catch {
      // AbortError from close() is expected; anything else is a dropped link.
      if (closed) return 'done';
      return fail();
    }
  };

  void (async () => {
    for (;;) {
      const outcome = await run();
      if (closed || outcome === 'done') break;
      onStatus?.('lost');
      attempt += 1;
      const delay = Math.min(baseDelay * attempt, 15000);
      await sleep(delay);
      if (closed) break;
      // A fresh AbortController per attempt so close() still aborts the one
      // that is actually in flight.
      controller = new AbortController();
    }
    if (!closed) onError();
  })();

  return {
    close: () => {
      closed = true;
      controller.abort();
    },
  };
}
