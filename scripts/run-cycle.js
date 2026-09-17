/**
 * Orchestrates: refresh cache -> diff -> notify -> sync.
 * Replaces legacy scrape-all.js (child-process fan-out) with in-process calls
 * against packages/core, so LMS session handling stays in exactly one place.
 *
 * Data flow (§5):
 *   trigger -> core refresh -> diff -> no new? stop : discord post -> notion upsert
 *
 * Usage:
 *   node scripts/run-cycle.js [--scrape-only] [--limit=20] [--detail-limit=]
 *     [--skip-assignments] [--skip-details] [--no-cache]
 */
require('dotenv').config();
const path = require('path');

const CORE_ROOT = path.resolve(__dirname, '..', 'packages', 'core', 'src');
const scraper = require(path.join(CORE_ROOT, 'scraper'));
const { normalizeAssignment, normalizeNotification, normalizeMessage } = require(path.join(CORE_ROOT, 'models'));
const { refreshCache } = require(path.join(CORE_ROOT, 'cache'));
const { closeDb } = require(path.join(CORE_ROOT, 'cache', 'store'));

const discord = require('../packages/integrations/discord/src');
const notion = require('../packages/integrations/notion/src');

function hasFlag(name) {
  return process.argv.includes(`--${name}`);
}

async function main() {
  const scrapeOnly = hasFlag('scrape-only');
  const skipAssignments = hasFlag('skip-assignments');
  const useCache = !hasFlag('no-cache');

  console.log('=== LMS Hub run-cycle ===');

  // 1. Refresh: scrape LMS (read-only guard active inside scraper)
  const todo = await scraper.scrapeTodo();
  console.log(`todo: ${todo.realItemCount ?? '?'} real items`);

  let assignmentsRaw = { assignments: [] };
  if (!skipAssignments) {
    assignmentsRaw = await scraper.scrapeAssignments().catch((e) => {
      console.log(`assignments step failed (continuing): ${e.message}`);
      return { assignments: [] };
    });
  } else {
    console.log('--- SKIP assignments ---');
  }

  const notifs = await scraper.scrapeNotifications().catch((e) => {
    console.log(`notifications step failed (continuing): ${e.message}`);
    return { rows: [], details: [] };
  });
  const inbox = await scraper.scrapeInbox().catch((e) => {
    console.log(`inbox step failed (continuing): ${e.message}`);
    return { rows: [], details: [] };
  });

  // 2. Normalize to shared models
  const safe = (fn, x) => { try { return fn(x); } catch { return null; } };
  const dedupe = (arr) => [...new Map(arr.map((x) => [x.id, x])).values()];
  const assignments = dedupe((assignmentsRaw.assignments || []).map((a) => safe(normalizeAssignment, a)).filter(Boolean));
  const notifications = dedupe([
    ...(notifs.rows || []).map((r) => safe(normalizeNotification, r)),
    ...(notifs.details || []).map((r) => safe(normalizeNotification, r)),
  ].filter(Boolean));
  const messages = dedupe([
    ...(inbox.rows || []).map((r) => safe(normalizeMessage, r)),
    ...(inbox.details || []).map((r) => safe(normalizeMessage, r)),
  ].filter(Boolean));

  // 3. Diff against cache
  let diff = { assignments: { added: [], changed: [] }, notifications: { added: [], changed: [] }, messages: { added: [], changed: [] }, hasNew: false };
  if (useCache) {
    diff = refreshCache({ assignments, notifications, messages });
  } else {
    diff = {
      assignments: { added: assignments.map((a) => a.id), changed: [], unchangedCount: 0 },
      notifications: { added: notifications.map((n) => n.id), changed: [], unchangedCount: 0 },
      messages: { added: messages.map((m) => m.id), changed: [], unchangedCount: 0 },
      hasNew: true,
    };
  }
  console.log(`diff: assignments +${diff.assignments.added.length} ~${diff.assignments.changed.length} | notifications +${diff.notifications.added.length} ~${diff.notifications.changed.length} | messages +${diff.messages.added.length} ~${diff.messages.changed.length}`);

  if (!diff.hasNew) {
    console.log('No new items — stopping.');
    closeDb();
    return;
  }
  if (scrapeOnly) {
    console.log('scrape-only: skipping notify/sync.');
    closeDb();
    return;
  }

  // 4. Notify + sync (stubs in Phase 0 — log only)
  await discord.postNewItems(diff);
  await notion.upsertItems(diff);
  console.log('Cycle complete.');
  closeDb();
}

if (require.main === module) {
  main().catch((e) => { console.error('ERROR:', e.message); try { closeDb(); } catch {} process.exit(1); });
}

module.exports = { main };
