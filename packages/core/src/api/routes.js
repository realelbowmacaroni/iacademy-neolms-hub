const { getAll, getSyncState } = require('../cache/store');

function listAssessments() {
  return getAll('assignments').map((r) => ({
    id: r.id,
    title: r.title,
    course: r.course,
    dueAt: r.due_at,
    url: r.url,
    status: r.status,
    scrapedAt: r.scraped_at,
    hash: r.hash,
  }));
}

function listNotifications() {
  return getAll('notifications').map((r) => ({
    id: r.id,
    from: r.sender,
    subject: r.subject,
    sentAt: r.sent_at,
    isUnread: !!r.is_unread,
    url: r.url,
    body: r.body,
    scrapedAt: r.scraped_at,
    hash: r.hash,
  }));
}

function listInbox() {
  return getAll('messages').map((r) => ({
    id: r.id,
    from: r.sender,
    class: r.class,
    subject: r.subject,
    sentAt: r.sent_at,
    isUnread: !!r.is_unread,
    url: r.url,
    body: r.body,
    scrapedAt: r.scraped_at,
    hash: r.hash,
  }));
}

function status() {
  return {
    lastRefreshAt: getSyncState('lastRefreshAt'),
    counts: {
      assignments: getAll('assignments').length,
      notifications: getAll('notifications').length,
      messages: getAll('messages').length,
    },
  };
}

module.exports = { listAssessments, listNotifications, listInbox, status };
