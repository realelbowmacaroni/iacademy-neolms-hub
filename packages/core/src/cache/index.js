const { getByIdMap, upsert, toAssignmentRow, toNotificationRow, toMessageRow, setSyncState } = require('./store');
const { diffItems, contentHash } = require('./diff');

function rowToItem(row, kind) {
  // Rows already carry hash; map back to a light item for diffing.
  return { id: row.id, hash: row.hash, _row: row, _kind: kind };
}

/**
 * refreshCache({ assignments, notifications, messages })
 * - diffs each collection against SQLite
 * - upserts new/changed rows
 * - returns { assignments: diff, notifications: diff, messages: diff, hasNew }
 */
function refreshCache({ assignments = [], notifications = [], messages = [] } = {}) {
  const results = {};

  const apply = (table, items, toRow) => {
    const oldById = getByIdMap(table);
    const withHash = items.map((i) => ({ ...i, hash: contentHash(i) }));
    const d = diffItems(oldById, withHash, (x) => x.hash);
    for (const item of [...d.added, ...d.changed.map((c) => c.after)]) {
      const { hash, ...rest } = item;
      upsert(table, rest, toRow);
    }
    // Include counts; strip heavy raw from response
    return {
      added: d.added.map((x) => x.id),
      changed: d.changed.map((c) => c.after.id),
      unchangedCount: d.unchanged.length,
    };
  };

  results.assignments = apply('assignments', assignments, toAssignmentRow);
  results.notifications = apply('notifications', notifications, toNotificationRow);
  results.messages = apply('messages', messages, toMessageRow);

  const hasNew =
    results.assignments.added.length > 0 ||
    results.notifications.added.length > 0 ||
    results.messages.added.length > 0 ||
    results.assignments.changed.length > 0 ||
    results.notifications.changed.length > 0 ||
    results.messages.changed.length > 0;

  setSyncState('lastRefreshAt', new Date().toISOString());
  return { ...results, hasNew };
}

module.exports = { refreshCache, rowToItem };
