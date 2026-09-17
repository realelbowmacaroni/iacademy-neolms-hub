/**
 * Notion integration stub (Phase 0).
 * Upserts rows into Notion DB from core diff — never scrapes directly.
 */
async function upsertItems(diff) {
  console.log('[notion stub] would upsert diff into Notion DB');
  if (!process.env.NOTION_TOKEN || !process.env.NOTION_DB_ID) {
    console.log('[notion stub] NOTION_TOKEN / NOTION_DB_ID not set — logging only.');
    return { upserted: false };
  }
  return { upserted: false, reason: 'not implemented in Phase 0' };
}

module.exports = { upsertItems };
