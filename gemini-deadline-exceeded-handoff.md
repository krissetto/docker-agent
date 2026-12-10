# Handoff: Gemini 4 (`gemini-4-neon`) `doRequest: ... context deadline exceeded` Errors

**Branch / HEAD investigated:** `subagents-reborn` @ `8e0dee118` (`google.golang.org/genai v1.79.1`, Go 1.27.0)  
**Observed error:**
```
error receiving from stream: doRequest: error sending request: Post "https://generativelanguage.googleapis.com/v1/models/gemini-4-neon:streamGenerateContent?alt=sse": context deadline exceeded
```

## TL;DR

This is **not** a Gemini thinking timeout, SDK request timeout, 5m stream idle timeout, or budget/subagent deadline. It is a **two-part issue**:

1. **Verified harness bug (direct amplifier):** `fallbackExecutor` and `modelerrors` treat *any* `context.DeadlineExceeded` as fatal parent cancellation without checking whether the parent context is actually done (`ctx.Err() != nil`). A transport-local timeout immediately aborts the turn on attempt 1 with 0 retries and no fallback. Because `google.golang.org/genai` defaults to 0 SDK retries (unlike `anthropic-sdk-go`, which defaults to 2), Gemini hits this immediately.
2. **Leading 60s trigger (environment/proxy transport, strongly supported, not yet wire-proven):** Go's hardcoded 1-minute HTTPS proxy `CONNECT` timeout (`src/net/http/transport.go:1995-2019`) firing when opening a tunnel through `HTTPS_PROXY`, which returns bare `context.DeadlineExceeded` (`Post "...": context deadline exceeded`).

---

## Verified Harness Bug

### 1. Transport-local `context.DeadlineExceeded` misclassified as fatal parent cancellation
- **`pkg/runtime/fallback.go:190-207` (`fallbackExecutor.classifyAttemptError`)**: returns immediately on `errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)` without checking `ctx.Err() != nil`. Because `*url.Error.Unwrap()` preserves `context.DeadlineExceeded`, a transport-local timeout under a live parent skips the default 2 retries (`modelerrors.DefaultRetries`) and any fallback models, records misleading `context-canceled` fallback telemetry (`fallback.go:358-367, 386-399`), and returns the raw error without the `model failed:` prefix.
- **`pkg/modelerrors/modelerrors.go:482-490, 585-593`**: `ClassifyModelError` and `isRetryableModelError` independently reject `context.DeadlineExceeded` **before** checking `net.Error.Timeout()` (which `*url.Error` satisfies for `context.DeadlineExceeded`).
- **`pkg/runtime/loop_steps.go:178-182, 208-215` (`handleStreamError`)**: suppresses only `context.Canceled`, so the unretried `context.DeadlineExceeded` is logged as `All models failed` and aborts the turn.

### Secondary harness notes (not causes of the 60s error)
- **5m idle-stall non-retry:** `errStreamIdle` (`pkg/runtime/streaming.go:52-57, 484-496`) is also classified as non-retryable on the same model, so without fallback models it fails the turn immediately.
- **`StreamAdapter.Close()`:** `pkg/model/provider/gemini/adapter.go:264-270, 412-416` only closes `g.done` and relies on request context cancellation to unblock a stuck SDK `Scan` (the managed runtime cancels the attempt context properly).

---

## Evidence for the 60-Second Trigger

- **Go stdlib (`src/net/http/transport.go:1995-2019`):** `Transport.dialConn` uses `testHookProxyConnectTimeout(ctx, 1*time.Minute)` around writing `CONNECT` and reading the proxy response, returning bare `connectCtx.Err()` (`context.DeadlineExceeded`) on expiry — producing the exact error string with no `proxyconnect` prefix and no `(Client.Timeout exceeded while awaiting headers)` suffix.
- **Managed API log evidence (`/home/agent/.cagent/managed-api/*/server.log`):**
  - 20 exact `gemini-4-neon` `All models failed` failures (`root`, `orchestrator`, `engineer`; across `low`/`high`/`xhigh`). **19 of 20** occurred **60.009–60.056 s** after the agent's preceding `Model selected` log (the 20th also has a 60.036 s gap with an interleaved selection).
  - 4 contemporaneous `api.anthropic.com` `context deadline exceeded` POST failures clustered around **~181.4 s** (3 × 60 s + `anthropic-sdk-go` retry backoff), pointing to the shared proxy/transport path rather than Gemini 4 itself.
- **What's not yet proven:** `Model selected` is not a wire timestamp and logs lack `httptrace` phase timings, so the 60 s wait is strongly linked to proxy `CONNECT` rather than wire-proven.

---

## Ruled Out (Skip Re-Checking)

- **Gemini 4 / `v1` config:** `kit/hackerspace.yaml` uses direct `provider: google` with no `base_url`, `service_tier`, budget, or fallback chain. `v1` is the default in `genai v1.79.1` (`client.go:196, 390-405`), and a bad API version/model returns HTTP 400/404, not a `doRequest` deadline.
- **HTTP client timeouts:** `pkg/httpclient/client.go:76-106` sets `http.Client.Timeout == 0`; `desktop_transport.go` clones `http.DefaultTransport` (`ResponseHeaderTimeout == 0`, 30s dial, 10s TLS).
- **Stream idle timeout:** `pkg/runtime/streaming.go:36-57` is **5m0s** (9 separate `model stream stalled after 5m0s` entries exist in the log, distinct from the 20 60s errors).
- **Context / budget / subagent / server deadlines:** Managed turns and async subagent wakes run on cancel-only `r.lifetime()` contexts (`pkg/runtime/session_driver.go:570-577, 631-646, 2074-2076`); no budgets are configured; 30s title generation and cache warmup are isolated paths.

---

## Recommended Next Steps

1. **Fix retry classification for transport-local deadlines:**
   - Update `pkg/runtime/fallback.go:190-207` so `context.DeadlineExceeded` only short-circuits as fatal when the parent `ctx.Err() != nil` (and pass that distinction into `modelerrors` or split parent-context expiry from transport timeouts in `pkg/modelerrors/modelerrors.go:482-490, 585-593`).
   - **Replay caution:** `genai@v1.79.1/continuation.go` automatically issues follow-up POST hops on checkpoint continuation tokens. Avoid blindly replaying an entire turn in `fallback.go` if the failing `stream` already emitted visible output on an earlier hop.
   - Add unit tests in `pkg/runtime/fallback_test.go` and `pkg/modelerrors/modelerrors_test.go` covering a `*url.Error{Err: context.DeadlineExceeded}` under a live parent context vs. an expired parent context.
2. **Wire-confirm the 60 s proxy stall:**
   - Check host proxy logs (`sbx policy log dev` / proxy daemon logs) around failure timestamps and verify whether IPv6/dual-stack fallback is stalling proxy `CONNECT`.
   - Optionally attach lightweight `httptrace.ClientTrace` phase timestamps (`ConnectStart/Done`, `GotConn`/`Reused`, `TLSHandshakeStart/Done`, `WroteRequest`, `GotFirstResponseByte`) to model request error logs so future timeouts immediately pinpoint the stuck phase.
