const { getByIdMap, upsert, toAssignmentRow, toNotificationRow, toMessageRow, setSyncState } = require('./store');
const { diffItems, contentHash } = require('./diff');
const { normalizeAssignment, normalizeNotification, normalizeMessage } = require('../models');

function rowToItem(row, kind) {
  // Rows already carry hash; map back to a light item for diffing.
  return { id: row.id, hash: row.hash, _row: row, _kind: kind };
}

function dedupeById(arr) {
  return [...new Map((arr || []).map((x) => [x && x.id, x])).values()].filter((x) => x && x.id);
}

/**
 * normalizeScraped({ assignmentsRaw, notifs, inbox })
 * Shared by scripts/run-cycle.js and api/server.js so both normalize identically.
 * Todo output is intentionally excluded: todo lists non-assessment items.
 */
function normalizeScraped({ assignmentsRaw = { assignments: [] }, notifs = { rows: [], details: [] }, inbox = { rows: [], details: [] } } = {}) {
  const safe = (fn, x) => { try { return fn(x); } catch { return null; } };
  const assignments = dedupeById((assignmentsRaw.assignments || []).map((a) => safe(normalizeAssignment, a)).filter(Boolean));
  const notifications = dedupeById([
    ...(notifs.rows || []).map((r) => safe(normalizeNotification, r)),
    ...(notifs.details || []).map((r) => safe(normalizeNotification, r)),
  ].filter(Boolean));
  const messages = dedupeById([
    ...(inbox.rows || []).map((r) => safe(normalizeMessage, r)),
    ...(inbox.details || []).map((r) => safe(normalizeMessage, r)),
  ].filter(Boolean));
  return { assignments, notifications, messages };
}

/**
 * refreshCache({ assignments, notifications, messages })
 * - diffs each collection against SQLite
 * - upserts new/changed rows
 * - returns { assignments: diff, notifications: diff, messages: diff, hasNew }
 * - each diff is { new: [ids], updated: [ids], unchanged: [ids] }
 */
function refreshCache({ assignments = [], notifications = [], messages = [] } = {}) {
  const results = {};

  const apply = (table, items, toRow) => {
    const oldById = getByIdMap(table);
    const withHash = items.map((i) => ({ ...i, hash: contentHash(i) }));
    const d = diffItems(oldById, withHash, (x) => x.hash);
    for (const item of [...d.new, ...d.updated.map((c) => c.after)]) {
      const { hash, ...rest } = item;
      upsert(table, rest, toRow);
    }
    // Spec shape: arrays of ids. Keep deprecated aliases for transition.
    return {
      new: d.new.map((x) => x.id),
      updated: d.updated.map((c) => c.after.id),
      unchanged: d.unchanged.map((x) => x.id),
      added: d.new.map((x) => x.id),
      changed: d.updated.map((c) => c.after.id),
      unchangedCount: d.unchanged.length,
    };
  };

  results.assignments = apply('assignments', assignments, toAssignmentRow);
  results.notifications = apply('notifications', notifications, toNotificationRow);
  results.messages = apply('messages', messages, toMessageRow);

  const hasNew =
    results.assignments.new.length > 0 ||
    results.notifications.new.length > 0 ||
    results.messages.new.length > 0 ||
    results.assignments.updated.length > 0 ||
    results.notifications.updated.length > 0 ||
    results.messages.updated.length > 0;

  setSyncState('lastRefreshAt', new Date().toISOString());
  return { ...results, hasNew };
}

module.exports = { refreshCache, rowToItem, dedupeById, normalizeScraped };
