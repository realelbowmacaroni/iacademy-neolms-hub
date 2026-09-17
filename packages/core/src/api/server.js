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
const { refreshCache } = require('../cache');
const { normalizeAssignment, normalizeNotification, normalizeMessage } = require('../models');
const scraper = require('../scraper');

const PORT = parseInt(process.env.CORE_API_PORT || '3031', 10);
const HOST = process.env.HOST || '127.0.0.1';

function createServer() {
  const app = express();
  app.use(express.json());

  app.get('/status', (req, res) => res.json(status()));
  app.get('/assessments', (req, res) => res.json({ count: undefined, items: listAssessments() }));
  app.get('/notifications', (req, res) => res.json({ items: listNotifications() }));
  app.get('/inbox', (req, res) => res.json({ items: listInbox() }));

  app.post('/refresh', async (req, res) => {
    try {
      const todo = await scraper.scrapeTodo();
      const assignmentsRaw = await scraper.scrapeAssignments().catch(() => ({ assignments: [] }));
      const notifs = await scraper.scrapeNotifications().catch(() => ({ rows: [], details: [] }));
      const inbox = await scraper.scrapeInbox().catch(() => ({ rows: [], details: [] }));

      const assignments = (assignmentsRaw.assignments || []).map((a) => {
        try { return normalizeAssignment(a); } catch { return null; }
      }).filter(Boolean);
      const notifications = [
        ...((notifs.rows || []).map((r) => { try { return normalizeNotification(r); } catch { return null; } })),
        ...((notifs.details || []).map((r) => { try { return normalizeNotification(r); } catch { return null; } })),
      ].filter(Boolean);
      const messages = [
        ...((inbox.rows || []).map((r) => { try { return normalizeMessage(r); } catch { return null; } })),
        ...((inbox.details || []).map((r) => { try { return normalizeMessage(r); } catch { return null; } })),
      ].filter(Boolean);

      // Dedupe by id (details overlap rows)
      const dedupe = (arr) => [...new Map(arr.map((x) => [x.id, x])).values()];
      const diff = refreshCache({
        assignments: dedupe(assignments),
        notifications: dedupe(notifications),
        messages: dedupe(messages),
      });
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
