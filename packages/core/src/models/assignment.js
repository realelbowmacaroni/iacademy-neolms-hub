const { z } = require('zod');

const AssignmentSchema = z.object({
  id: z.string().min(1),
  title: z.string().default(''),
  course: z.string().default(''),
  dueAt: z.string().nullable().default(null),
  url: z.string().default(''),
  status: z.string().default('unknown'),
  scrapedAt: z.string().default(''),
  raw: z.unknown().optional(),
});

function normalizeAssignment(input) {
  // Accepts raw scraper rows (todo realItems, assignments.json entries)
  // and coerces to the shared Assignment shape.
  if (!input || typeof input !== 'object') throw new Error('normalizeAssignment: invalid input');
  const id =
    input.id ||
    input.slug ||
    (input.url && String(input.url).match(/show\/([^?#/]+)/)?.[1]) ||
    (input.absUrl && String(input.absUrl).match(/show\/([^?#/]+)/)?.[1]) ||
    null;
  if (!id) throw new Error('normalizeAssignment: cannot derive id');
  const title =
    input.title ||
    (input.text ? String(input.text).slice(0, 300) : '') ||
    (input.h1 && input.h1[0]) ||
    '';
  const url = input.url || input.absUrl || (input.links && input.links[0] && input.links[0].absUrl) || '';
  return AssignmentSchema.parse({
    id: String(id),
    title: String(title).slice(0, 300),
    course: String(input.course || input.class || '').slice(0, 200),
    dueAt: input.dueAt || input.dueText || input.sent || null,
    url: String(url || ''),
    status: String(input.status || input.kind || 'unknown'),
    scrapedAt: input.scrapedAt || new Date().toISOString(),
    raw: input,
  });
}

module.exports = { AssignmentSchema, normalizeAssignment };
