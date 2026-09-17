const fs = require('fs');
const path = require('path');

// Repo root = 4 levels up from packages/core/src/scraper/
// (scraper -> src -> core -> packages -> root)
function repoRoot() {
  if (process.env.LMS_HUB_ROOT) return process.env.LMS_HUB_ROOT;
  return path.resolve(__dirname, '..', '..', '..', '..');
}

function ensureDir(dir) {
  if (!fs.existsSync(dir)) fs.mkdirSync(dir, { recursive: true });
}

function outputDir() {
  const d = process.env.OUTPUT_DIR || path.join(repoRoot(), 'output');
  ensureDir(d);
  return d;
}

function saveJson(filename, data) {
  const dir = outputDir();
  const full = path.join(dir, filename);
  ensureDir(path.dirname(full));
  fs.writeFileSync(full, JSON.stringify(data, null, 2));
  console.log(`Saved ${full}`);
  return full;
}

function saveHtml(filename, html) {
  const dir = outputDir();
  const full = path.join(dir, filename);
  fs.writeFileSync(full, html);
  console.log(`Saved ${full}`);
  return full;
}

function absUrl(href, base) {
  try {
    return new URL(href, base).href;
  } catch {
    return href;
  }
}

function arg(name, def = undefined) {
  const prefix = `--${name}=`;
  const found = process.argv.find(a => a.startsWith(prefix));
  if (found) return found.slice(prefix.length);
  if (process.argv.includes(`--${name}`)) return true;
  return def;
}

function limit(defaultN = 50) {
  const v = arg('limit', process.env.SCRAPE_LIMIT || String(defaultN));
  const n = parseInt(v, 10);
  return Number.isFinite(n) ? n : defaultN;
}

function timestamp() {
  return new Date().toISOString();
}

module.exports = { ensureDir, outputDir, repoRoot, saveJson, saveHtml, absUrl, arg, limit, timestamp };
