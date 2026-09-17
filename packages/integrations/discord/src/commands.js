/**
 * Slash command definitions + handlers. Handlers call core's read endpoints
 * on demand and reuse format.js embeds so bot output matches webhook posts.
 */
const { SlashCommandBuilder } = require('discord.js');
const core = require('./core-client');
const { formatAssignment, formatMessage, truncate } = require('./format');

const DEFAULT_LIMIT = 5;
const MAX_LIMIT = 10;

function clampLimit(v) {
  const n = parseInt(v ?? DEFAULT_LIMIT, 10);
  if (Number.isNaN(n)) return DEFAULT_LIMIT;
  return Math.min(Math.max(n, 1), MAX_LIMIT);
}

const definitions = [
  new SlashCommandBuilder()
    .setName('pending')
    .setDescription('Show pending assessments sorted by due date')
    .addIntegerOption((o) => o.setName('limit').setDescription(`Max items (1-${MAX_LIMIT}, default ${DEFAULT_LIMIT})`).setMinValue(1).setMaxValue(MAX_LIMIT))
    .addStringOption((o) => o.setName('course').setDescription('Filter by course name substring'))
    .toJSON(),
  new SlashCommandBuilder()
    .setName('inbox')
    .setDescription('Show recent inbox messages')
    .addIntegerOption((o) => o.setName('limit').setDescription(`Max items (1-${MAX_LIMIT}, default ${DEFAULT_LIMIT})`).setMinValue(1).setMaxValue(MAX_LIMIT))
    .addBooleanOption((o) => o.setName('unread-only').setDescription('Only unread (default true)'))
    .toJSON(),
  new SlashCommandBuilder().setName('status').setDescription('Show LMS Hub cache status').toJSON(),
];

function sortByDue(items) {
  const ts = (x) => {
    const t = x.dueAt ? new Date(x.dueAt).getTime() : NaN;
    return Number.isNaN(t) ? Infinity : t;
  };
  return [...items].sort((a, b) => ts(a) - ts(b));
}

function sortBySent(items) {
  const ts = (x) => {
    const t = x.sentAt ? new Date(x.sentAt).getTime() : NaN;
    return Number.isNaN(t) ? 0 : t;
  };
  return [...items].sort((a, b) => ts(b) - ts(a));
}

async function handlePending(interaction) {
  const limit = clampLimit(interaction.options.getInteger('limit'));
  const course = (interaction.options.getString('course') || '').toLowerCase().trim();
  const all = await core.fetchAssessments();
  const filtered = course ? all.filter((a) => String(a.course || '').toLowerCase().includes(course)) : all;
  const items = sortByDue(filtered).slice(0, limit);
  if (items.length === 0) {
    return { content: course ? `✅ No pending items matching "${truncate(course, 100)}".` : '✅ No pending assessments in cache.' };
  }
  const head = `📝 Pending assessments (${items.length}/${filtered.length}${course ? ` matching "${truncate(course, 60)}"` : ''})`;
  return { content: truncate(head, 2000), embeds: items.map((a) => formatAssignment(a)) };
}

async function handleInbox(interaction) {
  const limit = clampLimit(interaction.options.getInteger('limit'));
  const unreadOnly = interaction.options.getBoolean('unread-only') ?? true;
  const all = await core.fetchInbox();
  const filtered = unreadOnly ? all.filter((m) => m.isUnread !== false) : all;
  const items = sortBySent(filtered).slice(0, limit);
  if (items.length === 0) {
    return { content: unreadOnly ? '✅ Inbox zero — nothing unread.' : '✅ Inbox is empty.' };
  }
  const head = `✉️ Inbox — ${unreadOnly ? 'unread' : 'recent'} (${items.length}/${filtered.length})`;
  return { content: truncate(head, 2000), embeds: items.map((m) => formatMessage(m)) };
}

async function handleStatus(interaction) {
  void interaction;
  const s = await core.fetchStatus();
  const c = s.counts || {};
  const lines = [
    '📊 **LMS Hub status**',
    `Assignments: **${c.assignments ?? '?'}** | Notifications: **${c.notifications ?? '?'}** | Messages: **${c.messages ?? '?'}**`,
    s.lastRefreshAt ? `Last refresh: ${s.lastRefreshAt}` : 'Last refresh: never',
  ];
  return { content: lines.join('\n') };
}

async function dispatch(interaction) {
  if (!interaction.isChatInputCommand()) return null;
  switch (interaction.commandName) {
    case 'pending':
      return handlePending(interaction);
    case 'inbox':
      return handleInbox(interaction);
    case 'status':
      return handleStatus(interaction);
    default:
      return { content: `Unknown command: ${interaction.commandName}`, ephemeral: true };
  }
}

module.exports = { definitions, dispatch, handlePending, handleInbox, handleStatus };
