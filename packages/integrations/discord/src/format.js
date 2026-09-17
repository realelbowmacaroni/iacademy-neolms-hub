/**
 * Shared Discord formatting — used by both webhook push (cycle) and bot slash commands.
 * Returns plain embed objects compatible with webhook JSON and discord.js EmbedBuilder payloads.
 *
 * Limits enforced (Discord API):
 * - message content <= 2000 chars, embeds <= 10 per message
 * - embed title <= 256, description <= 4096, total <= 6000, fields <= 25
 */

const MAX_TITLE = 256;
const MAX_DESC = 4096;
const MAX_MSG_CONTENT = 2000;
const MAX_EMBEDS_PER_MSG = 10;

const COLORS = {
  assignment: 0x5865f2, // blurple
  assignmentUrgent: 0xed4245, // red (overdue / <=48h)
  notification: 0xfee75c, // yellow
  message: 0x57f287, // green
  updated: 0xfee75c,
  isNew: 0x57f287,
};

function stripHtml(s) {
  if (s == null) return '';
  return String(s)
    .replace(/<br\s*\/?>/gi, '\n')
    .replace(/<\/p\s*>/gi, '\n')
    .replace(/<[^>]*>/g, '')
    .replace(/&nbsp;/g, ' ')
    .replace(/&amp;/g, '&')
    .replace(/&lt;/g, '<')
    .replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"')
    .replace(/&#39;/g, "'")
    .trim();
}

function truncate(s, max) {
  const str = String(s ?? '');
  if (str.length <= max) return str;
  return str.slice(0, Math.max(0, max - 1)).trimEnd() + '…';
}

function shortDate(iso) {
  if (!iso) return 'no due date';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso).slice(0, 100);
  return d.toLocaleString();
}

function dueUrgency(dueAt) {
  if (!dueAt) return 'none';
  const t = new Date(dueAt).getTime();
  if (Number.isNaN(t)) return 'unknown';
  const ms = t - Date.now();
  if (ms < 0) return 'overdue';
  if (ms <= 48 * 3600 * 1000) return 'soon';
  return 'later';
}

function prefix(isUpdate) {
  return isUpdate ? '✏️ Updated' : '🆕 New';
}

function formatAssignment(a, { isUpdate = false } = {}) {
  const urgency = dueUrgency(a.dueAt);
  const color = urgency === 'overdue' || urgency === 'soon' ? COLORS.assignmentUrgent : COLORS.assignment;
  const flag = urgency === 'overdue' ? ' ⏰ OVERDUE' : urgency === 'soon' ? ' ⚠️ due soon' : '';
  const title = truncate(`📝 ${a.title || '(untitled assignment)'}${flag}`, MAX_TITLE);
  const lines = [
    `${prefix(isUpdate)} assignment`,
    a.course ? `**Course:** ${truncate(a.course, 200)}` : null,
    `**Due:** ${shortDate(a.dueAt)}`,
    a.status && a.status !== 'unknown' ? `**Status:** ${truncate(a.status, 60)}` : null,
  ].filter(Boolean);
  return {
    title,
    description: truncate(lines.join('\n'), MAX_DESC),
    url: a.url || undefined,
    color,
    timestamp: a.scrapedAt || undefined,
    footer: a.id ? { text: `id: ${a.id}` } : undefined,
  };
}

function formatNotification(n, { isUpdate = false } = {}) {
  const title = truncate(`🔔 ${n.subject || '(no subject)'}`, MAX_TITLE);
  const body = truncate(stripHtml(n.body || ''), 900);
  const lines = [
    `${prefix(isUpdate)} notification`,
    n.from ? `**From:** ${truncate(n.from, 200)}` : null,
    n.sentAt ? `**Sent:** ${shortDate(n.sentAt)}` : null,
    body ? '' : null,
    body || null,
  ].filter((x) => x !== null);
  return {
    title,
    description: truncate(lines.join('\n'), MAX_DESC),
    url: n.url || undefined,
    color: COLORS.notification,
    timestamp: n.sentAt || n.scrapedAt || undefined,
    footer: n.id ? { text: `id: ${n.id}` } : undefined,
  };
}

function formatMessage(m, { isUpdate = false } = {}) {
  const title = truncate(`✉️ ${m.subject || '(no subject)'}`, MAX_TITLE);
  const body = truncate(stripHtml(m.body || ''), 900);
  const lines = [
    `${prefix(isUpdate)} inbox message`,
    m.from ? `**From:** ${truncate(m.from, 200)}` : null,
    m.class ? `**Class:** ${truncate(m.class, 200)}` : null,
    m.sentAt ? `**Sent:** ${shortDate(m.sentAt)}` : null,
    m.isUnread === false ? null : '**Unread**',
    body ? '' : null,
    body || null,
  ].filter((x) => x !== null);
  return {
    title,
    description: truncate(lines.join('\n'), MAX_DESC),
    url: m.url || undefined,
    color: COLORS.message,
    timestamp: m.sentAt || m.scrapedAt || undefined,
    footer: m.id ? { text: `id: ${m.id}` } : undefined,
  };
}

/**
 * Resolve a diff ({new:[ids], updated:[ids]}) against a lookup map into full items.
 * itemsById: Map<string,object> | plain object. Missing ids are returned as {id} shells.
 */
function resolveIds(ids, itemsById) {
  const get = (id) => {
    if (!itemsById) return { id };
    if (typeof itemsById.get === 'function') return itemsById.get(id) || { id };
    return itemsById[id] || { id };
  };
  return (ids || []).map((id) => (typeof id === 'string' ? get(id) : id));
}

/**
 * Build one or more Discord message payloads ({content, embeds}) from a cycle diff.
 * Caps at 10 embeds per payload; caller sends payloads in order.
 */
function buildCycleMessages(diff, itemsById, { mention = '' } = {}) {
  const aNew = resolveIds(diff?.assignments?.new, itemsById);
  const aUpd = resolveIds(diff?.assignments?.updated, itemsById);
  const nNew = resolveIds(diff?.notifications?.new, itemsById);
  const nUpd = resolveIds(diff?.notifications?.updated, itemsById);
  const mNew = resolveIds(diff?.messages?.new, itemsById);
  const mUpd = resolveIds(diff?.messages?.updated, itemsById);

  const embeds = [
    ...aNew.map((a) => formatAssignment(a, { isUpdate: false })),
    ...aUpd.map((a) => formatAssignment(a, { isUpdate: true })),
    ...nNew.map((n) => formatNotification(n, { isUpdate: false })),
    ...nUpd.map((n) => formatNotification(n, { isUpdate: true })),
    ...mNew.map((m) => formatMessage(m, { isUpdate: false })),
    ...mUpd.map((m) => formatMessage(m, { isUpdate: true })),
  ];

  const counts =
    `+${aNew.length} ~${aUpd.length} assignments | ` +
    `+${nNew.length} ~${nUpd.length} notifications | ` +
    `+${mNew.length} ~${mUpd.length} messages`;
  const header = truncate(`📚 LMS Hub update — ${counts}`, MAX_MSG_CONTENT);

  if (embeds.length === 0) return [{ content: truncate(`✅ LMS Hub — no new items. ${counts}`, MAX_MSG_CONTENT), embeds: [] }];

  const chunks = [];
  for (let i = 0; i < embeds.length; i += MAX_EMBEDS_PER_MSG) {
    chunks.push(embeds.slice(i, i + MAX_EMBEDS_PER_MSG));
  }
  return chunks.map((chunk, i) => ({
    content: truncate(i === 0 ? `${mention ? mention + ' ' : ''}${header}` : `${header} (part ${i + 1}/${chunks.length})`, MAX_MSG_CONTENT),
    embeds: chunk,
  }));
}

module.exports = {
  formatAssignment,
  formatNotification,
  formatMessage,
  buildCycleMessages,
  resolveIds,
  truncate,
  stripHtml,
  MAX_EMBEDS_PER_MSG,
  COLORS,
};
