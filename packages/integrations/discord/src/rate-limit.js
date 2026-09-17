/**
 * Discord rate-limit / backoff handling.
 * - Serial queue: ~1 request/sec per webhook (Discord allows ~30/min per webhook).
 * - Honors HTTP 429 `retry_after` (seconds, may be fractional) and x-ratelimit-reset.
 * - Exponential backoff + jitter on 429/5xx, max 3 retries. Never throws for 429 —
 *   returns { ok:false, retryable:true } so callers can log and continue the cycle.
 */

const MIN_INTERVAL_MS = 1100;
const MAX_RETRIES = 3;

let _lastSendAt = 0;
let _queue = Promise.resolve();

function sleep(ms) {
  return new Promise((r) => setTimeout(r, ms));
}

function jitter(ms) {
  return ms + Math.floor(Math.random() * 250);
}

function getRetryAfterMs(res, body) {
  // Webhook 429 body: { retry_after: <seconds>, global, message }
  if (body && typeof body.retry_after === 'number') return Math.ceil(body.retry_after * 1000);
  const resetAfter = res.headers.get('retry-after');
  if (resetAfter) {
    const s = Number(resetAfter);
    if (!Number.isNaN(s)) return Math.ceil(s * 1000);
  }
  const reset = res.headers.get('x-ratelimit-reset-after');
  if (reset) {
    const s = Number(reset);
    if (!Number.isNaN(s)) return Math.ceil(s * 1000);
  }
  return null;
}

/**
 * fetchDiscord(url, init) — single attempt with 429/5xx retry + pacing.
 * Always paced through the shared queue; concurrent callers serialize here.
 */
function fetchDiscord(url, init) {
  const run = async () => {
    const gap = Date.now() - _lastSendAt;
    if (gap < MIN_INTERVAL_MS) await sleep(MIN_INTERVAL_MS - gap);

    let attempt = 0;
    let backoffMs = 1000;
    for (;;) {
      let res;
      try {
        res = await fetch(url, init);
      } catch (e) {
        // Network error: retry with backoff, then give up as retryable.
        if (attempt >= MAX_RETRIES) return { ok: false, retryable: true, error: `network: ${e.message}` };
        await sleep(jitter(backoffMs));
        backoffMs *= 2;
        attempt += 1;
        continue;
      }
      _lastSendAt = Date.now();

      if (res.ok) return { ok: true, res };

      let body = null;
      try {
        body = await res.json();
      } catch {
        body = null;
      }

      if (res.status === 429) {
        const waitMs = getRetryAfterMs(res, body) ?? jitter(backoffMs);
        if (attempt >= MAX_RETRIES) {
          return { ok: false, retryable: true, status: 429, error: `rate limited (retry_after ${waitMs}ms, giving up)`, body };
        }
        await sleep(waitMs);
        backoffMs *= 2;
        attempt += 1;
        continue;
      }

      if (res.status >= 500 && res.status < 600 && attempt < MAX_RETRIES) {
        await sleep(jitter(backoffMs));
        backoffMs *= 2;
        attempt += 1;
        continue;
      }

      return { ok: false, retryable: false, status: res.status, error: `discord HTTP ${res.status}`, body };
    }
  };

  // Serialize through the shared queue so bursts from a big diff don't 429.
  const queued = _queue.then(run, run);
  // Keep the chain alive even if a caller ignores rejections (run never rejects, but be safe).
  _queue = queued.then(() => undefined, () => undefined);
  return queued;
}

module.exports = { fetchDiscord, MIN_INTERVAL_MS, MAX_RETRIES };
