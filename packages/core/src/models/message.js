const { z } = require('zod');

const MessageSchema = z.object({
  id: z.string().min(1),
  from: z.string().default(''),
  class: z.string().default(''),
  subject: z.string().default(''),
  sentAt: z.string().nullable().default(null),
  isUnread: z.boolean().default(true),
  url: z.string().default(''),
  body: z.string().default(''),
  attachments: z.array(z.unknown()).default([]),
  scrapedAt: z.string().default(''),
  raw: z.unknown().optional(),
});

function normalizeMessage(input) {
  if (!input || typeof input !== 'object') throw new Error('normalizeMessage: invalid input');
  const id =
    input.id ||
    (input.url && String(input.url).match(/message=([^&#]+)/)?.[1]) ||
    (input.absUrl && String(input.absUrl).match(/message=([^&#]+)/)?.[1]) ||
    null;
  if (!id) throw new Error('normalizeMessage: cannot derive id');
  return MessageSchema.parse({
    id: String(id),
    from: String(input.from || '').slice(0, 200),
    class: String(input.class || '').slice(0, 200),
    subject: String(input.subject || '').slice(0, 300),
    sentAt: input.sentAt || input.sent || null,
    isUnread: input.isUnread ?? (input.read ? !/^yes$/i.test(String(input.read)) : true),
    url: String(input.url || input.absUrl || input.href || ''),
    body: String(input.body || '').slice(0, 8000),
    attachments: Array.isArray(input.attachments) ? input.attachments : [],
    scrapedAt: input.scrapedAt || new Date().toISOString(),
    raw: input,
  });
}

module.exports = { MessageSchema, normalizeMessage };
