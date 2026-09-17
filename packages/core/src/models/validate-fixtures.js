/**
 * Validates current ./output/*.json fixtures against shared models.
 * Usage: npm run test:models
 */
require('dotenv').config();
const fs = require('fs');
const path = require('path');
const { normalizeNotification } = require('./notification');
const { normalizeMessage } = require('./message');

const ROOT_OUTPUT = process.env.OUTPUT_DIR || path.resolve(__dirname, '..', '..', '..', '..', 'output');

function load(name) {
  const full = path.join(ROOT_OUTPUT, name);
  if (!fs.existsSync(full)) {
    console.log(`SKIP ${name} (not found)`);
    return null;
  }
  return JSON.parse(fs.readFileSync(full, 'utf8'));
}

function main() {
  let ok = 0;
  let failed = 0;

  const notifs = load('notifications.json');
  if (notifs && Array.isArray(notifs.rows)) {
    for (const r of notifs.rows.slice(0, 50)) {
      try {
        normalizeNotification(r);
        ok++;
      } catch (e) {
        failed++;
        console.log(`notification normalize failed id=${r.id}: ${e.message}`);
      }
    }
  }
  const notifDetails = load('notification-details.json');
  if (notifDetails && Array.isArray(notifDetails.notifications)) {
    for (const r of notifDetails.notifications.slice(0, 50)) {
      try {
        normalizeNotification(r);
        ok++;
      } catch (e) {
        failed++;
        console.log(`notification-detail normalize failed id=${r.id}: ${e.message}`);
      }
    }
  }

  const inbox = load('inbox.json');
  if (inbox && Array.isArray(inbox.rows)) {
    for (const r of inbox.rows.slice(0, 50)) {
      try {
        normalizeMessage(r);
        ok++;
      } catch (e) {
        failed++;
        console.log(`message normalize failed id=${r.id}: ${e.message}`);
      }
    }
  }

  console.log(`\nModels validation: ${ok} ok, ${failed} failed.`);
  if (failed) process.exit(1);
}

main();
