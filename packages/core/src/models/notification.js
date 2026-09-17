const { z } = require('zod');

const NotificationSchema = z.object({
  id: z.string().min(1),
  from: z.string().default(''),
  subject: z.string().default(''),
  sentAt: z.string().nullable().default(null),
  isUnread: z.boolean().default(true),
  url: z.string().default(''),
  body: z.string().default(''),
  scrapedAt: z.string().default(''),
  raw: z.unknown().optional(),
});

function normalizeNotification(input) {
  if (!input || typeof input !== 'object') throw new Error('normalizeNotification: invalid input');
  const id =
    input.id ||
    (input.url && String(input.url).match(/notification=([^&#]+)/)?.[1]) ||
    (input.absUrl && String(input.absUrl).match(/notification=([^&#]+)/)?.[1]) ||
    null;
  if (!id) throw new Error('normalizeNotification: cannot derive id');
  return NotificationSchema.parse({
    id: String(id),
    from: String(input.from || '').slice(0, 200),
    subject: String(input.subject || '').slice(0, 300),
    sentAt: input.sentAt || input.sent || null,
    isUnread: input.isUnread ?? (input.read ? !/^yes$/i.test(String(input.read)) : true),
    url: String(input.url || input.absUrl || input.href || ''),
    body: String(input.body || '').slice(0, 8000),
    scrapedAt: input.scrapedAt || new Date().toISOString(),
    raw: input,
  });
}

module.exports = { NotificationSchema, normalizeNotification };
