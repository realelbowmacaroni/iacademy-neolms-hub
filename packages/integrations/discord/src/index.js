/**
 * Discord integration (Phase 2).
 * Cycle push path: run-cycle.js -> postNewItems(diff, { itemsById }) -> webhook.
 * This package never scrapes LMS directly. On-demand reads go through core-client.js (bot).
 */
const { postCycleToWebhook } = require('./webhook');

async function postNewItems(diff, ctx = {}) {
  const count = (d) => d?.new?.length ?? d?.added?.length ?? 0;
  const summary = {
    assignments: count(diff?.assignments),
    notifications: count(diff?.notifications),
    messages: count(diff?.messages),
  };
  if (!diff || diff.hasNew === false) {
    console.log('[discord] no new items — skipping post.');
    return { posted: false, reason: 'no-new-items', summary };
  }
  try {
    const result = await postCycleToWebhook(diff, ctx.itemsById);
    return { ...result, summary };
  } catch (e) {
    // Fail-open: cache is already updated; don't fail the whole cycle on notify errors.
    console.error(`[discord] post failed (continuing cycle): ${e.message}`);
    return { posted: false, reason: 'exception', error: e.message, summary };
  }
}

module.exports = { postNewItems };
