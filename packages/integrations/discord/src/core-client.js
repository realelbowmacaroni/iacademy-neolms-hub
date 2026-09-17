/**
 * Minimal read client for core's internal REST API. Used by bot slash commands.
 * Reads NEVER scrape — they serve the SQLite cache (see packages/core/src/api/server.js).
 */
const path = require('path');
require('dotenv').config();
require('dotenv').config({ path: path.resolve(__dirname, '..', '..', '..', '..', '.env') });

function baseUrl() {
  return (process.env.CORE_API_URL || 'http://127.0.0.1:3031').replace(/\/+$/, '');
}

async function getJson(path, { timeoutMs = 8000 } = {}) {
  const ctrl = new AbortController();
  const t = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const res = await fetch(`${baseUrl()}${path}`, { signal: ctrl.signal });
    if (!res.ok) throw new Error(`core ${path} -> HTTP ${res.status}`);
    return await res.json();
  } catch (e) {
    if (e.name === 'AbortError') throw new Error(`core ${path} timed out after ${timeoutMs}ms (is core:api running?)`);
    throw new Error(`core ${path} unreachable: ${e.message} (is core:api running at ${baseUrl()}?)`);
  } finally {
    clearTimeout(t);
  }
}

async function fetchAssessments() {
  const data = await getJson('/assessments');
  return Array.isArray(data) ? data : data.items || [];
}

async function fetchInbox() {
  const data = await getJson('/inbox');
  return Array.isArray(data) ? data : data.items || [];
}

async function fetchNotifications() {
  const data = await getJson('/notifications');
  return Array.isArray(data) ? data : data.items || [];
}

async function fetchStatus() {
  return getJson('/status');
}

module.exports = { baseUrl, fetchAssessments, fetchInbox, fetchNotifications, fetchStatus };
