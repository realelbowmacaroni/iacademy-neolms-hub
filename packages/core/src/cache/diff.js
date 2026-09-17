const crypto = require('crypto');

function stableStringify(value) {
  // Key-order-stable stringify so {a:1,b:2} and {b:2,a:1} hash identically.
  if (value === null || typeof value !== 'object') return JSON.stringify(value);
  if (Array.isArray(value)) return `[${value.map(stableStringify).join(',')}]`;
  const keys = Object.keys(value).sort();
  return `{${keys.map((k) => `${JSON.stringify(k)}:${stableStringify(value[k])}`).join(',')}}`;
}

function stableHash(obj) {
  const json = stableStringify(obj);
  return crypto.createHash('sha256').update(json).digest('hex').slice(0, 32);
}

/**
 * diffItems(oldById: Map<string, {hash}>, newItems: Array<{id, hash-ish fields}>)
 * Returns { new, updated, unchanged } as arrays of items (spec shape).
 * Deprecated aliases kept for transition: added (=new), changed (=updated),
 * unchangedCount (=unchanged.length).
 * Caller decides what "hash" means (content hash excluding scrapedAt).
 */
function diffItems(oldById, newItems, hashFn) {
  const added = [];
  const changed = [];
  const unchanged = [];
  const seen = new Set();
  for (const item of newItems) {
    if (!item || !item.id) continue;
    seen.add(item.id);
    const h = hashFn ? hashFn(item) : item.hash || stableHash(item);
    const prev = oldById.get(item.id);
    if (!prev) {
      added.push(item);
    } else if ((prev.hash || '') !== h) {
      changed.push({ before: prev, after: item });
    } else {
      unchanged.push(item);
    }
  }
  return {
    new: added,
    updated: changed,
    unchanged,
    seenIds: [...seen],
    // deprecated aliases
    added,
    changed,
    unchangedCount: unchanged.length,
  };
}

function contentHash(item) {
  // Exclude volatile fields (scrapedAt, raw) from change detection.
  const { scrapedAt, raw, hash, ...rest } = item || {};
  return stableHash(rest);
}

module.exports = { stableHash, diffItems, contentHash };
