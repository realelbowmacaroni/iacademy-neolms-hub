/**
 * Discord integration stub (Phase 0).
 * Diffs come from core — this package never scrapes directly.
 */
async function postNewItems(diff) {
  const count = (d) => d?.new?.length ?? d?.added?.length ?? 0;
  const summary = {
    assignments: count(diff.assignments),
    notifications: count(diff.notifications),
    messages: count(diff.messages),
  };
  console.log(`[discord stub] would post: +${summary.assignments} assignments, +${summary.notifications} notifications, +${summary.messages} messages`);
  if (!process.env.DISCORD_WEBHOOK_URL) {
    console.log('[discord stub] DISCORD_WEBHOOK_URL not set — logging only.');
    return { posted: false };
  }
  return { posted: false, reason: 'not implemented in Phase 0' };
}

module.exports = { postNewItems };
