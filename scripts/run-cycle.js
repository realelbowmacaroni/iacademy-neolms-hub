/**
 * Orchestrates: refresh cache -> diff -> notify -> sync.
 * Replaces legacy scrape-all.js (child-process fan-out) with in-process calls
 * against packages/core, so LMS session handling stays in exactly one place.
 *
 * Data flow (§5):
 *   trigger -> core refresh -> diff -> no new? stop : discord post -> notion upsert
 *
 * Usage:
 *   node scripts/run-cycle.js [--scrape-only] [--skip-assignments] [--no-cache] [--help]
 *     [--limit=20] [--detail-limit=0]
 *   --limit / --detail-limit are read by the scrapers via process.argv/env
 *   (see packages/core/src/scraper/util.js); they need no explicit plumbing here.
 *   Todo output is logged only — todo lists non-assessment items by design.
 *
 * Schedule (Proxmox/Docker host, every 30 min, host crontab):
 *   0,30 * * * * cd /opt/lms-hub && docker compose run --rm core npm run cycle >> /var/log/lms-cycle.log 2>&1
 * Schedule (Windows Task Scheduler):
 *   schtasks /create /tn "LMS Hub cycle" /tr "cmd /c cd /d C:\path\lms-hub && npm run cycle" /sc minute /mo 30
 */
require('dotenv').config();
const fs = require('fs');
const path = require('path');

const CORE_ROOT = path.resolve(__dirname, '..', 'packages', 'core', 'src');
const scraper = require(path.join(CORE_ROOT, 'scraper'));
const { refreshCache, normalizeScraped } = require(path.join(CORE_ROOT, 'cache'));
const { closeDb, defaultDbPath } = require(path.join(CORE_ROOT, 'cache', 'store'));

const discord = require('../packages/integrations/discord/src');
const notion = require('../packages/integrations/notion/src');

function hasFlag(name) {
  return process.argv.includes(`--${name}`);
}

function printHelp() {
  console.log(`LMS Hub run-cycle
Usage: node scripts/run-cycle.js [options]
  --scrape-only        refresh + diff, skip notify/sync
  --skip-assignments   skip assignment details step
  --no-cache           treat everything as new (skip SQLite diff)
  --limit=N            cap list loops (read by scrapers via argv/env SCRAPE_LIMIT)
  --detail-limit=N     cap detail fetches, 0 = no cap
  --help, -h           show this help (no scraping)`);
}

function lockPath() {
  return path.join(path.dirname(defaultDbPath()), '.cycle.lock');
}

function acquireLock() {
  const fp = lockPath();
  fs.mkdirSync(path.dirname(fp), { recursive: true });
  if (fs.existsSync(fp)) {
    const pid = (fs.readFileSync(fp, 'utf8') || '').trim();
    if (pid && pid !== String(process.pid)) {
      try {
        process.kill(Number(pid), 0); // throws if not running
        console.error(`Another cycle is running (pid ${pid}) — exiting.`);
        process.exit(2);
      } catch {
        console.log(`Removing stale lock (pid ${pid}).`);
      }
    }
  }
  fs.writeFileSync(fp, String(process.pid));
  const release = () => { try { if (fs.existsSync(fp)) fs.unlinkSync(fp); } catch {} };
  process.on('exit', release);
  process.on('SIGINT', () => { release(); process.exit(130); });
  process.on('SIGTERM', () => { release(); process.exit(143); });
  return release;
}

async function main() {
  if (hasFlag('help') || process.argv.includes('-h')) {
    printHelp();
    return;
  }
  const releaseLock = acquireLock();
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

  // 2. Normalize to shared models (shared helper — same as POST /refresh)
  const { assignments, notifications, messages } = normalizeScraped({ assignmentsRaw, notifs, inbox });

  // 3. Diff against cache (spec shape: { new, updated, unchanged })
  let diff = { assignments: { new: [], updated: [] }, notifications: { new: [], updated: [] }, messages: { new: [], updated: [] }, hasNew: false };
  if (useCache) {
    diff = refreshCache({ assignments, notifications, messages });
  } else {
    const ids = (arr) => arr.map((x) => x.id);
    diff = {
      assignments: { new: ids(assignments), updated: [], unchanged: [] },
      notifications: { new: ids(notifications), updated: [], unchanged: [] },
      messages: { new: ids(messages), updated: [], unchanged: [] },
      hasNew: true,
    };
  }
  console.log(`diff: assignments +${diff.assignments.new.length} ~${diff.assignments.updated.length} | notifications +${diff.notifications.new.length} ~${diff.notifications.updated.length} | messages +${diff.messages.new.length} ~${diff.messages.updated.length}`);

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

  // 4. Notify + sync. Discord gets hydrated items (diff carries ids only).
  const itemsById = new Map([
    ...assignments.map((a) => [a.id, a]),
    ...notifications.map((n) => [n.id, n]),
    ...messages.map((m) => [m.id, m]),
  ]);
  await discord.postNewItems(diff, { itemsById });
  await notion.upsertItems(diff);
  console.log('Cycle complete.');
  closeDb();
}

if (require.main === module) {
  main().catch((e) => { console.error('ERROR:', e.message); try { closeDb(); } catch {} process.exit(1); });
}

module.exports = { main };
