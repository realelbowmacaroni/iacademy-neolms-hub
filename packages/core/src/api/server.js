/**
 * Minimal internal REST surface for core.
 * Reads NEVER scrape — they serve the SQLite cache.
 * POST /refresh triggers scrape -> normalize -> store -> diff.
 *
 * Usage: npm run core:api  (binds HOST env, default 127.0.0.1; Docker sets HOST=0.0.0.0)
 */
require('dotenv').config();
const express = require('express');
const { listAssessments, listNotifications, listInbox, status } = require('./routes');
const { refreshCache, normalizeScraped } = require('../cache');
const scraper = require('../scraper');

const PORT = parseInt(process.env.CORE_API_PORT || '3031', 10);
const HOST = process.env.HOST || '127.0.0.1';

function createServer() {
  const app = express();
  app.use(express.json());

  app.get('/status', (req, res) => res.json(status()));
  app.get('/assessments', (req, res) => {
    const items = listAssessments();
    res.json({ count: items.length, items });
  });
  app.get('/notifications', (req, res) => res.json({ items: listNotifications() }));
  app.get('/inbox', (req, res) => res.json({ items: listInbox() }));

  app.post('/refresh', async (req, res) => {
    try {
      const todo = await scraper.scrapeTodo();
      const assignmentsRaw = await scraper.scrapeAssignments().catch(() => ({ assignments: [] }));
      const notifs = await scraper.scrapeNotifications().catch(() => ({ rows: [], details: [] }));
      const inbox = await scraper.scrapeInbox().catch(() => ({ rows: [], details: [] }));

      // Shared normalize+dedupe (same as scripts/run-cycle.js). Todo excluded by design.
      const diff = refreshCache(normalizeScraped({ assignmentsRaw, notifs, inbox }));
      void todo;
      res.json({ ok: true, diff });
    } catch (e) {
      res.status(500).json({ ok: false, error: e.message });
    }
  });

  return app;
}

if (require.main === module) {
  const app = createServer();
  app.listen(PORT, HOST, () => console.log(`core API listening on ${HOST}:${PORT}`));
}

module.exports = { createServer };
