const crypto = require('crypto');

function stableHash(obj) {
  const json = JSON.stringify(obj);
  return crypto.createHash('sha256').update(json).digest('hex').slice(0, 32);
}

/**
 * diffItems(oldById: Map<string, {hash}>, newItems: Array<{id, hash-ish fields}>)
 * Returns { added, changed, unchanged } as arrays of items.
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
  return { added, changed, unchanged, seenIds: [...seen] };
}

function contentHash(item) {
  // Exclude volatile fields (scrapedAt, raw) from change detection.
  const { scrapedAt, raw, hash, ...rest } = item || {};
  return stableHash(rest);
}

module.exports = { stableHash, diffItems, contentHash };
