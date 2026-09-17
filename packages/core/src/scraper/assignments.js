/**
 * READ-ONLY scraper: assignment details.
 * Targets:
 *   - https://iacademy-college.neolms.com/student_assignments/due/... (from To-do)
 *     which resolves (redirect_if_one=true) to the real assignment page, and
 *   - https://iacademy-college.neolms.com/student_dropbox_assignment/show/...
 * URLs come from the To-do list (output/todo.json) or --url=<full-url>.
 * JUST READS THE PAGE. NEVER fills, uploads, or clicks submit.
 *
 * Usage:
 *   node scrape-assignment.js [--url=https://.../student_dropbox_assignment/show/123] [--limit=20]
 *   (no --url = resolve dueUrls + assignmentUrls from output/todo.json; run scrape-todo.js first)
 */
require('dotenv').config();
const fs = require('fs');
const path = require('path');
const { createAuthedPage } = require('./auth');
const { outputDir, saveJson, saveHtml, limit, timestamp, arg } = require('./util');

async function extractAssignment(page) {
  return await page.evaluate(() => {
    const text = (sel) => document.querySelector(sel)?.innerText?.trim() || '';
    const all = (sel) => Array.from(document.querySelectorAll(sel)).map(e => e.innerText.trim()).filter(Boolean);
    return {
      pageTitle: document.title,
      h1: all('h1').slice(0, 5),
      h2: all('h2').slice(0, 10),
      // Common NEO LMS assignment fields — best-effort, plus full text fallback
      bodyText: (document.body?.innerText || '').slice(0, 15000),
      links: Array.from(document.querySelectorAll('a[href]')).slice(0, 100).map(a => ({
        text: (a.innerText || '').trim().slice(0, 200),
        href: a.getAttribute('href'),
      })),
      attachments: Array.from(document.querySelectorAll('a[href]')).map(a => ({
        text: (a.innerText || '').trim().slice(0, 200),
        href: a.getAttribute('href'),
      })).filter(a => /download|attachment|file|resource|\.pdf|\.docx?|\.pptx?|\.zip/i.test((a.href || '') + ' ' + (a.text || ''))).slice(0, 50),
      dueText: text('body').match(/(due[^.\n]{0,120})/i)?.[1] || '',
    };
  });
}

async function scrapeAssignments() {
  const singleUrl = arg('url', null);
  const max = limit(20);
  let urls = [];

  if (singleUrl && singleUrl !== true) {
    urls = [singleUrl];
  } else {
    const todoPath = path.join(outputDir(), 'todo.json');
    if (!fs.existsSync(todoPath)) {
      throw new Error('No --url given and output/todo.json not found. Run `npm run scrape:todo` first.');
    }
    const todo = JSON.parse(fs.readFileSync(todoPath, 'utf8'));
    urls = [...(todo.assignmentUrls || []), ...(todo.dueUrls || [])].slice(0, max);
    if (!urls.length) {
      console.log('No assignment/due URLs in todo.json — nothing to do.');
      return;
    }
  }

  // Safety: only allow assignment detail + due-list pages (read-only scope).
  // NOTHING else — no submit, no task/new, no account pages.
  const ALLOWED = [/student_dropbox_assignment\/show/i, /student_assignments\/due\//i, /student_assignments\/list\//i];
  for (const u of urls) {
    if (!ALLOWED.some((re) => re.test(u))) {
      throw new Error(`Refusing to visit out-of-scope URL (read-only scope): ${u}`);
    }
  }

  const { browser, page } = await createAuthedPage();
  const dir = outputDir();
  const results = [];
  try {
    let i = 0;
    for (const url of urls) {
      i++;
      console.log(`[${i}/${urls.length}] GET ${url}`);
      await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 60000 });
      await page.waitForTimeout(2500);
      const finalUrl = page.url();
      if (finalUrl !== url) console.log(`  redirected -> ${finalUrl}`);

      // If we landed on a due-list page (multiple items), harvest the
      // per-item show links and scrape each one read-only.
      let showLinks = [];
      if (/student_assignments\/due\//i.test(finalUrl) && !/student_dropbox_assignment\/show/i.test(finalUrl)) {
        showLinks = await page.evaluate(() => {
          const abs = (h) => { try { return new URL(h, location.href).href; } catch { return h; }; };
          return [...new Set(
            Array.from(document.querySelectorAll('a[href]'))
              .map(a => a.getAttribute('href'))
              .filter(h => h && /student_dropbox_assignment\/show/i.test(h))
              .map(abs)
          )].slice(0, 20);
        });
        console.log(`  due page lists ${showLinks.length} assignment(s)`);
        saveHtml(`due-${i}.html`, await page.content());
        await page.screenshot({ path: path.join(dir, `due-${i}.png`) }).catch(() => {});
        for (const showUrl of showLinks.slice(0, max)) {
          console.log(`  GET ${showUrl}`);
          await page.goto(showUrl, { waitUntil: 'domcontentloaded', timeout: 60000 });
          await page.waitForTimeout(2000);
          const slug = showUrl.match(/show\/([^?#/]+)/)?.[1] || `item-${i}`;
          await page.screenshot({ path: path.join(dir, `assignment-${slug}.png`) });
          saveHtml(`assignment-${slug}.html`, await page.content());
          results.push({ scrapedAt: timestamp(), url: showUrl, duePage: url, finalUrl: page.url(), slug, ...(await extractAssignment(page)) });
        }
        continue;
      }

      const slug = finalUrl.match(/show\/([^?#/]+)/)?.[1] || `item-${i}`;
      await page.screenshot({ path: path.join(dir, `assignment-${slug}.png`) });
      const html = await page.content();
      saveHtml(`assignment-${slug}.html`, html);
      const data = await extractAssignment(page);
      results.push({ scrapedAt: timestamp(), url, slug, finalUrl, ...data });
    }
    saveJson('assignments.json', { scrapedAt: timestamp(), count: results.length, assignments: results });
    console.log('Done. No forms were filled or submitted (read-only guard active).');
    return { scrapedAt: timestamp(), count: results.length, assignments: results };
  } finally {
    await browser.close();
  }
}

module.exports = { scrapeAssignments, extractAssignment };

if (require.main === module) {
  scrapeAssignments().catch(e => { console.error('ERROR:', e.message); process.exit(1); });
}
