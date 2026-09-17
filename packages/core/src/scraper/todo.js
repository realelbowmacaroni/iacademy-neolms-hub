/**
 * READ-ONLY scraper: user_dashboard To-do block.
 * Target: https://iacademy-college.neolms.com/user_dashboard
 * Extracts the whole To-do list with details. NEVER submits anything.
 *
 * Usage:
 *   node scrape-todo.js [--limit=50]
 */
require('dotenv').config();
const path = require('path');
const { BASE_URL, createAuthedPage } = require('./auth');
const { outputDir, saveJson, saveHtml, absUrl, limit, timestamp } = require('./util');

async function scrapeTodo() {
  const { browser, page } = await createAuthedPage();
  const dir = outputDir();
  try {
    const url = `${BASE_URL}/user_dashboard`;
    console.log(`GET ${url}`);

    // Capture the To-do widget AJAX payload (POST /user_to_do_widget/tasks)
    // — this is a READ of your own tasks, not a submission.
    let widgetPayload = null;
    page.on('response', async (resp) => {
      try {
        if (resp.url().includes('/user_to_do_widget/')) {
          const text = await resp.text();
          widgetPayload = { url: resp.url(), status: resp.status(), body: text.slice(0, 20000) };
          try {
            widgetPayload.json = JSON.parse(text);
          } catch { /* html fragment, not JSON */ }
        }
      } catch {}
    });

    await page.goto(url, { waitUntil: 'domcontentloaded', timeout: 60000 });
    // Wait for the To-do widget spinner to be replaced by real content
    try {
      await page.waitForFunction(
        () => {
          const w = document.querySelector('.user_todo_widget');
          if (!w) return false;
          if (w.querySelector('.lds-rolling, .loading')) return false;
          return (w.innerText || '').trim().length > 0 || w.querySelector('a,li') !== null;
        },
        { timeout: 20000 }
      );
      console.log('To-do widget loaded.');
    } catch {
      console.log('To-do widget still loading after 20s — extracting what is present.');
    }
    await page.waitForTimeout(2000);
    await page.screenshot({ path: path.join(dir, 'dashboard.png') });
    saveHtml('dashboard.html', await page.content());
    if (widgetPayload) {
      saveJson('todo-widget-raw.json', { scrapedAt: timestamp(), ...widgetPayload });
    }

    // Generic To-do extraction — NEO LMS markup varies, so try several strategies
    // and keep raw HTML for anything unmatched. The widget root is .user_todo_widget.
    const todo = await page.evaluate((base) => {
      const out = { strategies: {}, items: [] };
      const abs = (h) => { try { return new URL(h, base).href; } catch { return h; }; };

      // Strategy 0 (preferred): the known NEO LMS widget root
      let container = document.querySelector('.user_todo_widget');
      if (container) out.strategies.container = '.user_todo_widget (known selector)';

      // Strategy 1: element whose heading/text contains "To-do" / "Todo" / "To do"
      const headings = Array.from(document.querySelectorAll('h1,h2,h3,h4,.widget-title,.panel-title,.block-title'));
      const todoHeading = headings.find(h => /to[-\s]?do/i.test(h.innerText || ''));
      if (todoHeading) {
        out.strategies.heading = todoHeading.innerText.trim();
        // container = closest widget/panel/card/section, else parent (only if Strategy 0 missed)
        if (!container) container = todoHeading.closest('.widget,.panel,.card,.block,section,div') || todoHeading.parentElement;
      }

      const collectLinks = (root) => {
        if (!root) return [];
        return Array.from(root.querySelectorAll('a[href]')).map(a => ({
          text: (a.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 300),
          href: a.getAttribute('href'),
          absUrl: abs(a.getAttribute('href')),
          title: a.getAttribute('title') || '',
        })).filter(l => l.text || l.href);
      };

      const collectRows = (root) => {
        if (!root) return [];
        const rows = root.querySelectorAll('li, tr, .todo-item, .task, [class*="todo"], [class*="task"]');
        return Array.from(rows).slice(0, 200).map(el => {
          const links = Array.from(el.querySelectorAll('a[href]')).map(a => ({
            text: (a.innerText || '').trim().slice(0, 200),
            href: a.getAttribute('href'),
            absUrl: abs(a.getAttribute('href')),
            cls: (a.className || '').toString().slice(0, 100),
          }));
          return {
            text: (el.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 500),
            html: el.outerHTML.slice(0, 2000),
            liClass: (el.className || '').toString().slice(0, 100),
            links,
          };
        }).filter(r => r.text);
      };

      if (container) {
        out.strategies.container = (container.className || '').toString().slice(0, 200);
        out.items = collectRows(container);
        out.linksInContainer = collectLinks(container);
      }

      // Strategy 2: whole-page fallback — any link to dropbox assignment
      const allAnchors = Array.from(document.querySelectorAll('a[href]')).map(a => ({
        text: (a.innerText || '').trim().replace(/\s+/g, ' ').slice(0, 300),
        href: a.getAttribute('href'),
        absUrl: abs(a.getAttribute('href')),
      }));
      out.assignmentLinks = allAnchors.filter(a =>
        /student_dropbox_assignment\/show/i.test(a.href || '')
      );
      // NEO LMS nests due items behind /student_assignments/due/<classId>
      // (often with ?redirect_if_one=true which lands straight on the show page).
      out.dueLinks = allAnchors.filter(a =>
        /student_assignments\/due\//i.test(a.href || '')
      );
      out.allTodoLikeLinks = allAnchors.filter(a =>
        /assignment|quiz|dropbox|lesson|due|todo|task/i.test((a.href || '') + ' ' + (a.text || ''))
      ).slice(0, 200);

      out.pageTitle = document.title;
      out.bodyTextSnippet = (document.body?.innerText || '').slice(0, 3000);
      return out;
    }, BASE_URL);

    const max = limit(200);
    const assignmentUrls = [...new Set(todo.assignmentLinks.map(l => l.absUrl))].slice(0, max);
    const dueUrls = [...new Set((todo.dueLinks || []).map(l => l.absUrl))].slice(0, max);

    // Classify items: only assessment/quiz/lesson links are real actionable
    // to-dos. Group headers + collapse buttons have empty hrefs (toggleList),
    // profile nudges point at /account/, and the "+" button at /task/new.
    function classify(item) {
      const hrefs = item.links.map(l => l.href || '');
      const classes = item.links.map(l => l.cls || '').join(' ');
      if (/toggleList/i.test(classes) || /centreIcon/i.test(item.liClass || '')) {
        return { kind: 'control', reason: 'expand/collapse toggle (empty href)' };
      }
      if (hrefs.every(h => !h)) {
        return { kind: 'control', reason: 'no link target' };
      }
      if (hrefs.some(h => /student_assignments\/due\//i.test(h) || /student_dropbox_assignment\/show/i.test(h))) {
        return { kind: 'assessment', reason: 'due/show assignment link' };
      }
      if (hrefs.some(h => /quiz|student_lessons\/list/i.test(h))) {
        return { kind: 'coursework', reason: 'quiz/lesson link' };
      }
      if (hrefs.some(h => /\/account\//i.test(h))) {
        return { kind: 'profile', reason: 'profile/account nudge' };
      }
      if (hrefs.some(h => /\/task\/new/i.test(h))) {
        return { kind: 'control', reason: 'add-item button' };
      }
      return { kind: 'other', reason: 'unrecognized link' };
    }
    const classified = todo.items.map(item => ({ ...item, ...classify(item) }));
    const realItems = classified.filter(i => ['assessment', 'coursework'].includes(i.kind));

    const result = {
      scrapedAt: timestamp(),
      source: `${BASE_URL}/user_dashboard`,
      todoHeading: todo.strategies.heading || null,
      todoContainerClass: todo.strategies.container || null,
      todoItemCount: todo.items.length, // raw <li> count (incl. toggles/controls)
      realItemCount: realItems.length, // actionable items only
      items: classified.slice(0, max), // all rows, each with kind + reason
      realItems: realItems.slice(0, max), // just the real to-dos
      linksInTodoBlock: (todo.linksInContainer || []).slice(0, max),
      assignmentUrls, // direct .../student_dropbox_assignment/show/... links (if any)
      dueUrls, // .../student_assignments/due/... links -> resolved by scrape-assignment.js
      todoLikeLinks: todo.allTodoLikeLinks,
      pageTitle: todo.pageTitle,
    };

    saveJson('todo.json', result);
    return result;
    console.log(`To-do rows: ${result.todoItemCount} (${result.realItemCount} real), assignment URLs: ${assignmentUrls.length}, due URLs: ${dueUrls.length}`);
    for (const r of realItems) console.log(`  REAL [${r.kind}] ${r.text}`);
    if (!result.todoItemCount) {
      console.log('WARNING: no To-do rows matched. Open output/dashboard.html + dashboard.png to adjust selectors.');
    }
  } finally {
    await browser.close();
  }
}

module.exports = { scrapeTodo };

if (require.main === module) {
  scrapeTodo().catch(e => { console.error('ERROR:', e.message); process.exit(1); });
}
