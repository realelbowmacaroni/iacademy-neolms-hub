/**
 * Webhook transport — fire-and-forget push from a cycle run.
 * Uses shared format.js payloads + rate-limit.js pacing. Fail-open: returns
 * { posted, ... } instead of throwing so run-cycle.js can continue to notion sync.
 */
const { buildCycleMessages } = require('./format');
const { fetchDiscord } = require('./rate-limit');

function webhookUrl() {
  return (process.env.DISCORD_WEBHOOK_URL || '').trim();
}

function mentionTag() {
  const role = (process.env.DISCORD_MENTION_ROLE_ID || '').trim();
  if (role) return `<@&${role}>`;
  return '';
}

async function postPayload(url, payload) {
  const r = await fetchDiscord(`${url}?wait=true`, {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ content: payload.content, embeds: payload.embeds }),
  });
  if (!r.ok) return { ok: false, error: r.error, status: r.status, retryable: r.retryable };
  let data = null;
  try {
    data = await r.res.json();
  } catch {
    data = null;
  }
  return { ok: true, id: data && data.id ? data.id : null };
}

async function postCycleToWebhook(diff, itemsById) {
  const url = webhookUrl();
  const messages = buildCycleMessages(diff, itemsById, { mention: mentionTag() });
  if (!url) {
    console.log('[discord] DISCORD_WEBHOOK_URL not set — logging only.');
    for (const m of messages) {
      console.log(`[discord dry-run] ${m.content} (${m.embeds.length} embeds)`);
      for (const e of m.embeds) console.log(`  - ${e.title}`);
    }
    return { posted: false, reason: 'no-webhook-url', messageCount: messages.length };
  }

  const ids = [];
  for (const [i, m] of messages.entries()) {
    const r = await postPayload(url, m);
    if (!r.ok) {
      console.error(`[discord] webhook post ${i + 1}/${messages.length} failed: ${r.error}`);
      return { posted: ids.length > 0, postedCount: ids.length, messageIds: ids, error: r.error, status: r.status };
    }
    if (r.id) ids.push(r.id);
    console.log(`[discord] posted ${i + 1}/${messages.length}${r.id ? ` (id ${r.id})` : ''}`);
  }
  return { posted: true, postedCount: messages.length, messageIds: ids };
}

module.exports = { postCycleToWebhook, postPayload, webhookUrl };
