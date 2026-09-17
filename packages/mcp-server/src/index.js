/**
 * MCP server stub (Phase 0).
 * Must only talk to core's internal API — never scrape directly.
 * Full tool definitions come in a later phase.
 */
const CORE_API = process.env.CORE_API_URL || 'http://127.0.0.1:3031';

async function listAssessments() {
  const res = await fetch(`${CORE_API}/assessments`);
  return res.json();
}

module.exports = { CORE_API, listAssessments };
