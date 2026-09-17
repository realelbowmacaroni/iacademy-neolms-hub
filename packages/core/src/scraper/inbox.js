/**
 * READ-ONLY scraper: inbox (FULL fetch).
 * 1) List: https://iacademy-college.neolms.com/inbox — parses the real data
 *    table (table.moveProfileImg tbody tr), Read? = title No/Yes.
 *    Follows pagination (?offset= links, e.g. count=72 limit=30 offset=30/60)
 *    until all pages merged. Defaults to ALL pages and ALL unread details.
 * 2) Detail per item: .../inbox/show?message=... — extracts from / class /
 *    sent / recipients / body / attachments / prev-next ids.
 * NEVER clicks Mark-as-read / Delete / Reply / Forward. Only GETs pages.
 *
 * Usage:
 *   node scrape-inbox.js [--limit=0] [--details=true] [--detail-limit=0] [--include-read=false]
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

async function extractInboxTable(page, base) {
  return await page.evaluate((baseUrl) => {
    const abs = (h) => { try { return new URL(h, baseUrl).href; } catch { return h; }; };
    const table = document.querySelector('table.moveProfileImg');
    const rows = [];
    if (table) {
      for (const tr of table.querySelectorAll('tbody tr')) {
        if (tr.querySelector('th')) continue; // header row
        const tds = tr.querySelectorAll('td');
        if (!tds.length) continue;
        const link = tr.querySelector('a[href*="inbox/show?message="]');
        const id = link ? (link.getAttribute('href').match(/message=([^&#]+)/) || [])[1]
          : (tr.querySelector('input[name="select[]"]')?.getAttribute('value') || null);
        const cells = Array.from(tds).map(td => (td.innerText || '').trim().replace(/\s+/g, ' '));
        // cols: [checkbox, #, From, Subject, Sent, Read?]
        const n = cells.length;
        const readCell = tds[n - 1];
        const readTitle = readCell?.querySelector('[title]')?.getAttribute('title') || '';
        const isRead = /^yes$/i.test(readTitle) || /^yes$/i.test((cells[n - 1] || '').trim());
        const fromCell = tds[2];
        const senderA = fromCell?.querySelector('a[href*="/user/show/"]');
        const classA = fromCell?.querySelector('a[href*="/class/show/"]');
        const avatar = tr.querySelector('img.avatar')?.getAttribute('src') || '';
        rows.push({
          id: id || null,
          num: cells[1] || '',
          from: cells[2]?.split(' SEG')[0]?.trim() || cells[2] || '',
          senderProfile: senderA?.getAttribute('href') || '',
          class: classA ? (classA.innerText || '').trim().slice(0, 200) : '',
          classUrl: classA ? abs(classA.getAttribute('href')) : '',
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
    const badgeText = document.body?.innerText || '';
    const unreadMsg = (badgeText.match(/(\d+)\s*Unread Messages?/i) || [])[1] || null;
    const unreadNotif = (badgeText.match(/(\d+)\s*Unread Notifications?/i) || [])[1] || null;
    const totalMatch = badgeText.match(/Inbox\s*(\d+)/i);
    const pagLinks = [...new Set(
      Array.from(document.querySelectorAll('a[href]'))
        .map(a => a.getAttribute('href'))
        .filter(h => h && /\/inbox/i.test(h) && /(offset|page|limit|per_page)/i.test(h))
        .map(h => abs(h))
    )];
    return { rows, unreadMsg, unreadNotif, inboxTotal: totalMatch ? totalMatch[1] : null, pagLinks, pageTitle: document.title };
  }, base);
}

async function extractMessageDetail(page) {
  return await page.evaluate(() => {
    const main = document.querySelector('#mainContent, .mainContent, [role="main"], #content') || document.body;
    const text = (main.innerText || '');
    const fromMatch = text.match(/From\s+(.+?)\s*\(\s*(.+?)\s*\)\s*@\s*(.+?)\s*(\(.+?ago\))?/);
    const toMatch = text.match(/\bTo\s+(.+?)(?:Hello everyone,|Hello,|Hi,|Dear)/s);
    const prevA = Array.from(document.querySelectorAll('a')).find(a => /previous/i.test(a.innerText || ''));
    const nextA = Array.from(document.querySelectorAll('a')).find(a => /^next$/i.test((a.innerText || '').trim()));
    const msgId = (u) => (u && u.match(/message=([^&#]+)/) || [])[1] || null;
    const attachments = Array.from(main.querySelectorAll('a[href]'))
      .map(a => ({ text: (a.innerText || '').trim().slice(0, 200), href: a.getAttribute('href') }))
      .filter(a => /download|attachment|file|\.pdf|\.docx?|\.pptx?|\.zip|\.png|\.jpe?g/i.test((a.href || '') + ' ' + (a.text || '')))
      .slice(0, 30);
    return {
      pageTitle: document.title,
      subject: document.querySelector('h1,h2')?.innerText?.trim()?.slice(0, 300) || '',
      from: fromMatch ? fromMatch[1].trim().slice(0, 200) : '',
      class: fromMatch ? fromMatch[2].trim().slice(0, 200) : '',
      sent: fromMatch ? (fromMatch[3] || '').trim().slice(0, 100) : '',
      relative: fromMatch ? (fromMatch[4] || '').trim().slice(0, 60) : '',
      recipients: toMatch ? toMatch[1].replace(/\s+/g, ' ').trim().slice(0, 1000) : '',
      body: text.replace(/\s+/g, ' ').trim().slice(0, 8000),
      attachments,
      prevId: msgId(prevA?.getAttribute('href')),
      nextId: msgId(nextA?.getAttribute('href')),
      links: Array.from(main.querySelectorAll('a[href]')).slice(0, 30).map(a => ({
        text: (a.innerText || '').trim().slice(0, 200),
        href: a.getAttribute('href'),
      })),
    };
  });
}

async function scrapeInbox() {
  const max = noCap(arg('limit', process.env.SCRAPE_LIMIT || '0'), 0);
  const withDetails = (arg('details', 'true') + '') !== 'false';
  const detailMax = noCap(arg('detail-limit', '0'), 0);
  const includeRead = (arg('include-read', 'false') + '') === 'true';

  const { browser, page } = await createAuthedPage();
  const dir = outputDir();
  try {
    const listUrl = `${BASE_URL}/inbox`;
    console.log(`GET ${listUrl}`);
    await page.goto(listUrl, { waitUntil: 'domcontentloaded', timeout: 60000 });
    await page.waitForTimeout(3000);
    await page.screenshot({ path: path.join(dir, 'inbox.png') });
    saveHtml('inbox.html', await page.content());

    let first = await extractInboxTable(page, BASE_URL);
    const allRows = [...first.rows];
    const seenIds = new Set(allRows.map(r => r.id).filter(Boolean));
    console.log(`Page 1: ${first.rows.length} rows (${first.rows.filter(r => r.isUnread).length} unread). Badge: ${first.unreadMsg} unread msgs / ${first.unreadNotif} unread notifs. Inbox total: ${first.inboxTotal}`);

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
      const t = await extractInboxTable(page, BASE_URL);
      let added = 0;
      for (const r of t.rows) {
        if (r.id && seenIds.has(r.id)) continue;
        seenIds.add(r.id);
        allRows.push(r);
        added++;
      }
      console.log(`  +${added} new rows (total ${allRows.length})`);
      for (const l of t.pagLinks) if (!visited.has(l)) queue.push(l);
      saveHtml(`inbox-page${pageNum}.html`, await page.content());
    }

    const unread = allRows.filter(r => r.isUnread);
    const targets = (includeRead ? allRows : unread).slice(0, max || undefined);
    const detailUrls = targets.map(r => r.absUrl).filter(Boolean);

    saveJson('inbox.json', {
      scrapedAt: timestamp(),
      source: listUrl,
      pageTitle: first.pageTitle,
      badgeUnreadMessages: first.unreadMsg,
      badgeUnreadNotifications: first.unreadNotif,
      inboxTotal: first.inboxTotal,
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
        const id = url.match(/message=([^&#]+)/)?.[1] || `m${i}`;
        console.log(`[${i}/${list.length}] GET message=${id}`);
        await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 60000 });
        await page.waitForTimeout(2000);
        await page.screenshot({ path: path.join(dir, `message-${id}.png`) });
        if (i <= 5 || list.length <= 10) saveHtml(`message-${id}.html`, await page.content());
        details.push({ scrapedAt: timestamp(), id, url, ...(await extractMessageDetail(page)) });
        if (i % 10 === 0) saveJson('message-details.json', { scrapedAt: timestamp(), count: details.length, messages: details });
      }
      saveJson('message-details.json', { scrapedAt: timestamp(), count: details.length, messages: details });
      return { rows: allRows, details };
    }
    return { rows: allRows, details: [] };
  } finally {
    await browser.close();
  }
}

module.exports = { scrapeInbox };

if (require.main === module) {
  scrapeInbox().catch(e => { console.error('ERROR:', e.message); process.exit(1); });
}
