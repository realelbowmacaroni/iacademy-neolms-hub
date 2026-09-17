/**
 * READ-ONLY scraper: notifications (FULL fetch).
 * 1) List: https://iacademy-college.neolms.com/notifications — parses the real
 *    data table (table.moveProfileImg tbody tr), Read? = title No/Yes.
 *    Follows pagination (?offset=/page= links, incl. AJAX-style hrefs) until
 *    no new pages. Defaults to ALL pages and ALL unread details.
 * 2) Detail per item: .../notifications/show?notification=... — extracts
 *    from / sent / relative time / body / prev-next ids.
 * NEVER clicks Mark-as-read / Delete. Only GETs pages.
 *
 * Usage:
 *   node scrape-notifications.js [--limit=0] [--details=true] [--detail-limit=0] [--include-read=false]
 *   limit/detail-limit: 0 or omitted = no cap (fetch everything).
 */
require('dotenv').config();
const path = require('path');
const { BASE_URL, createAuthedPage } = require('./auth');
const { outputDir, saveJson, saveHtml, timestamp, arg } = require('./util');

function noCap(v, def) {
  if (v === undefined || v === null || v === '') return def;
  const n = parseInt(v, 10);
  if (!Number.isFinite(n) || n <= 0) return 0; // 0 = no cap
  return n;
}

async function extractNotificationTable(page, base) {
  return await page.evaluate((baseUrl) => {
    const abs = (h) => { try { return new URL(h, baseUrl).href; } catch { return h; }; };
    const table = document.querySelector('table.moveProfileImg');
    const rows = [];
    if (table) {
      for (const tr of table.querySelectorAll('tbody tr')) {
        if (tr.querySelector('th')) continue; // header row
        const tds = tr.querySelectorAll('td');
        if (!tds.length) continue;
        const link = tr.querySelector('a[href*="notifications/show?notification="]');
        const id = link ? (link.getAttribute('href').match(/notification=([^&#]+)/) || [])[1]
          : (tr.querySelector('input[name="select[]"]')?.getAttribute('value') || null);
        const cells = Array.from(tds).map(td => (td.innerText || '').trim().replace(/\s+/g, ' '));
        // From = 3rd cell (avatar, name), Subject = 4th, Sent = 5th, Read? = 6th (title attr)
        const readCell = tds[tds.length - 1];
        const readTitle = readCell?.querySelector('[title]')?.getAttribute('title') || '';
        const readText = (cells[cells.length - 1] || '').trim();
        const isRead = /^yes$/i.test(readTitle) || /^yes$/i.test(readText);
        const avatar = tr.querySelector('img.avatar')?.getAttribute('src') || '';
        rows.push({
          id: id || null,
          from: cells[2] || cells[1] || '',
          subject: link ? (link.innerText || '').trim().slice(0, 300) : (cells[3] || ''),
          sent: cells[4] || '',
          read: isRead ? 'Yes' : 'No',
          isUnread: !isRead,
          href: link?.getAttribute('href') || null,
          absUrl: link ? abs(link.getAttribute('href')) : null,
          avatar: avatar ? abs(avatar) : '',
        });
      }
    }
    // nav badges: "23 Unread Notifications" / "23 Unread Messages"
    const badgeText = document.body?.innerText || '';
    const unreadNotif = (badgeText.match(/(\d+)\s*Unread Notifications?/i) || [])[1] || null;
    const unreadMsg = (badgeText.match(/(\d+)\s*Unread Messages?/i) || [])[1] || null;
    // list count: "List 27"
    const listCount = (badgeText.match(/Notifications?\s+List\s+(\d+)/i) || [])[1] || null;
    // pagination links (same-path with offset/page/limit params, incl. ajax_request hrefs)
    const pagLinks = [...new Set(
      Array.from(document.querySelectorAll('a[href]'))
        .map(a => a.getAttribute('href'))
        .filter(h => h && /notifications/i.test(h) && /(offset|page|limit|per_page)/i.test(h))
        .map(h => abs(h))
    )];
    return { rows, unreadNotif, unreadMsg, listCount, pagLinks, pageTitle: document.title };
  }, base);
}

async function extractNotificationDetail(page) {
  return await page.evaluate(() => {
    const main = document.querySelector('#mainContent, .mainContent, [role="main"], #content') || document.body;
    const fromMatch = (main.innerText || '').match(/From\s+(.+?)\s+@\s+(.+?)\s*(\(.+?ago\))?/);
    const prevA = Array.from(document.querySelectorAll('a')).find(a => /previous/i.test(a.innerText || ''));
    const nextA = Array.from(document.querySelectorAll('a')).find(a => /^next$/i.test((a.innerText || '').trim()));
    const notifId = (u) => (u && u.match(/notification=([^&#]+)/) || [])[1] || null;
    return {
      pageTitle: document.title,
      subject: document.querySelector('h1,h2')?.innerText?.trim()?.slice(0, 300) || '',
      from: fromMatch ? fromMatch[1].trim().slice(0, 200) : '',
      sent: fromMatch ? (fromMatch[2] || '').trim().slice(0, 100) : '',
      relative: fromMatch ? (fromMatch[3] || '').trim().slice(0, 60) : '',
      body: (main.innerText || '').replace(/\s+/g, ' ').trim().slice(0, 8000),
      prevId: notifId(prevA?.getAttribute('href')),
      nextId: notifId(nextA?.getAttribute('href')),
      links: Array.from(main.querySelectorAll('a[href]')).slice(0, 30).map(a => ({
        text: (a.innerText || '').trim().slice(0, 200),
        href: a.getAttribute('href'),
      })),
    };
  });
}

async function scrapeNotifications() {
  const max = noCap(arg('limit', process.env.SCRAPE_LIMIT || '0'), 0);
  const withDetails = (arg('details', 'true') + '') !== 'false';
  const detailMax = noCap(arg('detail-limit', '0'), 0);
  const includeRead = (arg('include-read', 'false') + '') === 'true';

  const { browser, page } = await createAuthedPage();
  const dir = outputDir();
  try {
    // ---- page 1 ----
    const listUrl = `${BASE_URL}/notifications`;
    console.log(`GET ${listUrl}`);
    await page.goto(listUrl, { waitUntil: 'domcontentloaded', timeout: 60000 });
    await page.waitForTimeout(3000);
    await page.screenshot({ path: path.join(dir, 'notifications.png') });
    saveHtml('notifications.html', await page.content());

    let first = await extractNotificationTable(page, BASE_URL);
    const allRows = [...first.rows];
    const seenIds = new Set(allRows.map(r => r.id).filter(Boolean));
    console.log(`Page 1: ${first.rows.length} rows (${first.rows.filter(r => r.isUnread).length} unread). Badge: ${first.unreadNotif} unread notifs / ${first.unreadMsg} unread msgs. List count: ${first.listCount}`);

    // ---- follow pagination (if any) ----
    const queue = [...first.pagLinks];
    const visited = new Set([listUrl]);
    let pageNum = 1;
    while (queue.length) {
      const url = queue.shift();
      if (visited.has(url)) continue;
      visited.add(url);
      if (max && allRows.length >= max) break;
      pageNum++;
      console.log(`GET (page ${pageNum}) ${url}`);
      await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 60000 });
      await page.waitForTimeout(2500);
      const t = await extractNotificationTable(page, BASE_URL);
      let added = 0;
      for (const r of t.rows) {
        if (r.id && seenIds.has(r.id)) continue;
        seenIds.add(r.id);
        allRows.push(r);
        added++;
      }
      console.log(`  +${added} new rows (total ${allRows.length})`);
      for (const l of t.pagLinks) if (!visited.has(l)) queue.push(l);
      saveHtml(`notifications-page${pageNum}.html`, await page.content());
    }

    const unread = allRows.filter(r => r.isUnread);
    const targets = (includeRead ? allRows : unread).slice(0, max || undefined);
    const detailUrls = targets.map(r => r.absUrl).filter(Boolean);

    saveJson('notifications.json', {
      scrapedAt: timestamp(),
      source: listUrl,
      pageTitle: first.pageTitle,
      badgeUnreadNotifications: first.unreadNotif,
      badgeUnreadMessages: first.unreadMsg,
      listCount: first.listCount,
      pagesVisited: visited.size,
      totalRows: allRows.length,
      unreadCount: unread.length,
      readCount: allRows.length - unread.length,
      rows: allRows,
      detailUrls,
    });
    console.log(`TOTAL: ${allRows.length} rows (${unread.length} unread) across ${visited.size} page(s). Detail URLs: ${detailUrls.length}`);

    if (withDetails && detailUrls.length) {
      const list = detailMax ? detailUrls.slice(0, detailMax) : detailUrls;
      const details = [];
      let i = 0;
      for (const url of list) {
        i++;
        const id = url.match(/notification=([^&#]+)/)?.[1] || `n${i}`;
        console.log(`[${i}/${list.length}] GET notification=${id}`);
        await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 60000 });
        await page.waitForTimeout(2000);
        await page.screenshot({ path: path.join(dir, `notification-${id}.png`) });
        if (i <= 5 || list.length <= 10) saveHtml(`notification-${id}.html`, await page.content());
        details.push({ scrapedAt: timestamp(), id, url, ...(await extractNotificationDetail(page)) });
        if (i % 10 === 0) saveJson('notification-details.json', { scrapedAt: timestamp(), count: details.length, notifications: details });
      }
      saveJson('notification-details.json', { scrapedAt: timestamp(), count: details.length, notifications: details });
      return { rows: allRows, details };
    }
    return { rows: allRows, details: [] };
  } finally {
    await browser.close();
  }
}

module.exports = { scrapeNotifications };

if (require.main === module) {
  scrapeNotifications().catch(e => { console.error('ERROR:', e.message); process.exit(1); });
}
