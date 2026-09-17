const fs = require('fs');
const path = require('path');
const Database = require('better-sqlite3');
const { contentHash } = require('./diff');

function defaultDbPath() {
  if (process.env.CACHE_PATH) return process.env.CACHE_PATH;
  return path.resolve(__dirname, '..', '..', '..', 'data', 'cache.db');
}

let _db = null;

function openDb(dbPath) {
  const full = dbPath || defaultDbPath();
  fs.mkdirSync(path.dirname(full), { recursive: true });
  const db = new Database(full);
  const schema = fs.readFileSync(path.join(__dirname, 'schema.sql'), 'utf8');
  db.exec(schema);
  return db;
}

function getDb() {
  if (!_db) _db = openDb();
  return _db;
}

function closeDb() {
  if (_db) {
    _db.close();
    _db = null;
  }
}

function upsert(table, item, mapFn) {
  const db = getDb();
  const row = mapFn(item);
  const cols = Object.keys(row);
  const placeholders = cols.map((c) => `@${c}`).join(', ');
  const updates = cols.filter((c) => c !== 'id').map((c) => `${c} = excluded.${c}`).join(', ');
  const stmt = db.prepare(
    `INSERT INTO ${table} (${cols.join(', ')}) VALUES (${placeholders}) ON CONFLICT(id) DO UPDATE SET ${updates}`
  );
  stmt.run(row);
}

const toAssignmentRow = (a) => ({
  id: a.id,
  title: a.title || '',
  course: a.course || '',
  due_at: a.dueAt || null,
  url: a.url || '',
  status: a.status || 'unknown',
  scraped_at: a.scrapedAt || '',
  hash: contentHash(a),
  raw_json: JSON.stringify(a.raw ?? a),
});

const toNotificationRow = (n) => ({
  id: n.id,
  sender: n.from || '',
  subject: n.subject || '',
  sent_at: n.sentAt || null,
  is_unread: n.isUnread ? 1 : 0,
  url: n.url || '',
  body: n.body || '',
  scraped_at: n.scrapedAt || '',
  hash: contentHash(n),
  raw_json: JSON.stringify(n.raw ?? n),
});

const toMessageRow = (m) => ({
  id: m.id,
  sender: m.from || '',
  class: m.class || '',
  subject: m.subject || '',
  sent_at: m.sentAt || null,
  is_unread: m.isUnread ? 1 : 0,
  url: m.url || '',
  body: m.body || '',
  scraped_at: m.scrapedAt || '',
  hash: contentHash(m),
  raw_json: JSON.stringify(m.raw ?? m),
});

function getAll(table) {
  return getDb().prepare(`SELECT * FROM ${table}`).all();
}

function getByIdMap(table) {
  const map = new Map();
  for (const r of getAll(table)) map.set(r.id, r);
  return map;
}

function setSyncState(key, value) {
  getDb().prepare(`INSERT INTO sync_state (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`).run(key, value);
}

function getSyncState(key) {
  const row = getDb().prepare(`SELECT value FROM sync_state WHERE key = ?`).get(key);
  return row ? row.value : null;
}

module.exports = {
  openDb,
  getDb,
  closeDb,
  upsert,
  toAssignmentRow,
  toNotificationRow,
  toMessageRow,
  getAll,
  getByIdMap,
  setSyncState,
  getSyncState,
  defaultDbPath,
};
