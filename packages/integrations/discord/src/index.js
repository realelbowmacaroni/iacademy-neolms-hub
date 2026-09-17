/**
 * Discord integration stub (Phase 0).
 * Diffs come from core — this package never scrapes directly.
 */
async function postNewItems(diff) {
  const summary = {
    assignments: diff.assignments?.added?.length ?? 0,
    notifications: diff.notifications?.added?.length ?? 0,
    messages: diff.messages?.added?.length ?? 0,
  };
  console.log(`[discord stub] would post: +${summary.assignments} assignments, +${summary.notifications} notifications, +${summary.messages} messages`);
  if (!process.env.DISCORD_WEBHOOK_URL) {
    console.log('[discord stub] DISCORD_WEBHOOK_URL not set — logging only.');
    return { posted: false };
  }
  return { posted: false, reason: 'not implemented in Phase 0' };
}

module.exports = { postNewItems };
