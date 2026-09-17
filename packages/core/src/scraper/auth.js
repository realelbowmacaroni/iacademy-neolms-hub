require('dotenv').config();
const fs = require('fs');
const path = require('path');
const { chromium } = require('playwright');

const BASE_URL = 'https://iacademy-college.neolms.com';
// packages/core/src/scraper/auth.js -> repo root is 4 levels up
const AUTH_FILE = process.env.AUTH_FILE || path.resolve(__dirname, '..', '..', '..', '..', 'auth.json');
const OUTPUT_DIR = process.env.OUTPUT_DIR || path.resolve(__dirname, '..', '..', '..', '..', 'output');

/**
 * READ-ONLY guard: block mutating endpoints only (blocklist), NOT all POSTs.
 * NEO LMS loads dashboard widgets (To-do, classes) via POST to *_widget/* —
 * those are reads and must be allowed. Only assignment/message/notification
 * submissions are blocked. Scrapers themselves never click submit buttons.
 */
const READONLY_BLOCK_PATTERNS = [
  /\/student_dropbox_assignment\/submit/i,
  /\/dropbox.*submit/i,
  /\/assignment.*submit/i,
  /\/quiz.*(submit|answer)/i,
  /\/task\/create/i,
  /\/task\/new/i,
  /\/message.*send/i,
  /\/inbox.*send/i,
  /\/comment/i,
  /\/upload/i,
  /\/attachment.*(create|upload)/i,
  /\/enroll/i,
];
async function enableReadOnlyGuard(page) {
  await page.route('**/*', (route) => {
    const req = route.request();
    const method = req.method().toUpperCase();
    const url = req.url();
    if (['POST', 'PUT', 'PATCH', 'DELETE'].includes(method)) {
      if (READONLY_BLOCK_PATTERNS.some((re) => re.test(url))) {
        console.log(`[READ-ONLY BLOCK] ${method} ${url}`);
        return route.abort('blockedbyclient');
      }
    }
    return route.continue();
  });
}

async function loginAndSaveContext(browser, context, page) {
  const userid = process.env.NEO_USERID;
  const password = process.env.NEO_PASSWORD;
  if (!userid || !password) {
    throw new Error('Missing NEO_USERID / NEO_PASSWORD in .env');
  }
  console.log(`Logging in as ${userid} ...`);
  // IMPORTANT: /log_in/form alone is a JS-less fragment — ajax_submit_login()
  // only exists on the full portal homepage. So log in via the homepage modal.
  await page.goto(BASE_URL, { waitUntil: 'domcontentloaded', timeout: 60000 });
  await page.waitForTimeout(2000);

  // Open the login popup (facebox modal). Fall back to direct navigation if click fails.
  // NOTE: there are 2 links to /log_in/form (mobile + desktop). The desktop
  // .roundedBtn reliably opens the modal; .first() hits the hidden mobile one.
  try {
    await page.locator('a.roundedBtn[href="/log_in/form"]').first().click({ timeout: 10000 });
    await page.locator('#userid').waitFor({ state: 'visible', timeout: 15000 });
  } catch (e) {
    console.log('Desktop login button failed, trying any login link...', e.message.slice(0, 200));
    try {
      await page.locator('a[href="/log_in/form"]').last().click({ timeout: 10000 });
      await page.locator('#userid').waitFor({ state: 'visible', timeout: 15000 });
    } catch (e2) {
      console.log('Login modal did not open via click, navigating directly...');
      await page.goto(`${BASE_URL}/log_in/form`, { waitUntil: 'domcontentloaded', timeout: 60000 });
    }
  }

  await page.fill('#userid', userid);
  await page.fill('#password', password);
  // "Remember me" extends the session lifetime so auth.json survives longer.
  await page.locator('#checkboxName').check().catch(() => {});
  if (!fs.existsSync(OUTPUT_DIR)) fs.mkdirSync(OUTPUT_DIR, { recursive: true });
  await page.screenshot({ path: path.join(OUTPUT_DIR, 'login-filled.png') }).catch(() => {});

  // Watch the AJAX login POST to report exact server response
  let loginResponse = null;
  page.on('response', async (resp) => {
    try {
      if (resp.url().includes('/log_in/submit_from_portal')) {
        loginResponse = { status: resp.status(), body: (await resp.text()).slice(0, 2000) };
      }
    } catch {}
  });

  await Promise.all([
    page.locator('#submit_button').click(),
    page.waitForLoadState('networkidle', { timeout: 30000 }).catch(() => {}),
  ]);
  await page.waitForTimeout(4000);
  if (loginResponse) {
    console.log(`Login POST status=${loginResponse.status} body=${loginResponse.body.slice(0, 500)}`);
  }
  const alerts = await page.locator('#alerts, .alert_block, .alert, [role="alert"]').allTextContents().catch(() => []);
  const alertText = alerts.join(' | ').trim();
  if (alertText) console.log('Login alert:', alertText.slice(0, 1000));

  const afterUrl = page.url();
  console.log('URL after login:', afterUrl);
  if (afterUrl.includes('/log_in')) {
    throw new Error(
      'Login failed — still on /log_in. ' +
      'If your account uses "Log in with Google" (iacademy.edu.ph), password login will not work. ' +
      'Run once with HEADLESS=false and log in manually (SSO) to create auth.json, then re-run headless.'
    );
  }
  await context.storageState({ path: AUTH_FILE });
  console.log(`Saved session to ${AUTH_FILE}`);
}

async function createAuthedPage(opts = {}) {
  const headless = opts.headless ?? process.env.HEADLESS !== 'false';
  const browser = await chromium.launch({ headless });
  const contextOptions = {
    userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36',
    viewport: { width: 1366, height: 768 },
  };
  let context;
  let needsLogin = true;

  if (fs.existsSync(AUTH_FILE) && !opts.fresh) {
    try {
      context = await browser.newContext({ ...contextOptions, storageState: AUTH_FILE });
      const probe = await context.newPage();
      await probe.goto(`${BASE_URL}/user_dashboard`, { waitUntil: 'domcontentloaded', timeout: 30000 });
      await probe.waitForTimeout(3000);
      const url = probe.url();
      // URL check is NOT enough: expired sessions redirect to the portal
      // homepage (no /log_in in URL). Verify a logged-in marker instead.
      const bodyText = (await probe.evaluate(() => document.body?.innerText || '').catch(() => ''));
      const loggedIn = /Unread Messages|Unread Notifications|Profile settings|Log out/i.test(bodyText);
      if (!url.includes('/log_in') && loggedIn) {
        needsLogin = false;
        await probe.close();
        console.log('Reused saved session from auth.json');
      } else {
        console.log('Saved session expired (no logged-in markers), re-logging in...');
        await probe.close();
        await context.close();
        context = null;
      }
    } catch (e) {
      console.log('Session reuse failed, re-logging in:', e.message);
      try { await context?.close(); } catch {}
      context = null;
    }
  }

  if (!context) {
    context = await browser.newContext(contextOptions);
  }
  const page = await context.newPage();
  if (needsLogin) {
    await loginAndSaveContext(browser, context, page);
  }
  // Enforce read-only AFTER login completes
  await enableReadOnlyGuard(page);
  return { browser, context, page };
}

module.exports = { BASE_URL, AUTH_FILE, createAuthedPage, enableReadOnlyGuard };
