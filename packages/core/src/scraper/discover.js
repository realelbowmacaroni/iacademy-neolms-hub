require('dotenv').config();
const fs = require('fs');
const path = require('path');
const { chromium } = require('playwright');

const BASE_URL = 'https://iacademy-college.neolms.com';
const OUTPUT_DIR = process.env.OUTPUT_DIR || require('path').resolve(__dirname, '..', '..', '..', '..', 'output');
const HEADLESS = process.env.HEADLESS !== 'false';
const CHECK_ONLY = process.env.CHECK_ONLY === 'true' || process.argv.includes('--check-only');

async function ensureDir(dir) {
  if (!fs.existsSync(dir)) fs.mkdirSync(dir, { recursive: true });
}

async function scrapeDiscover() {
  await ensureDir(OUTPUT_DIR);
  console.log(`Launching browser (headless=${HEADLESS})...`);
  const browser = await chromium.launch({ headless: HEADLESS });
  const context = await browser.newContext({
    userAgent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36',
    viewport: { width: 1366, height: 768 },
  });
  const page = await context.newPage();

  console.log(`Going to ${BASE_URL} ...`);
  await page.goto(BASE_URL, { waitUntil: 'domcontentloaded', timeout: 60000 });

  // NEO LMS shows an IE warning page + portal homepage. Find login entry.
  const title = await page.title();
  console.log('Page title:', title);
  await page.screenshot({ path: path.join(OUTPUT_DIR, '01-homepage.png') });

  // Try direct login form URL (discovered via site HTML)
  const loginUrl = `${BASE_URL}/log_in/form`;
  console.log(`Going to login form: ${loginUrl}`);
  await page.goto(loginUrl, { waitUntil: 'domcontentloaded', timeout: 60000 });
  await page.screenshot({ path: path.join(OUTPUT_DIR, '02-login-form.png') });

  const hasUserid = await page.locator('#userid').count();
  const hasPassword = await page.locator('#password').count();
  const hasSubmit = await page.locator('#submit_button').count();
  console.log(`Login form fields found: #userid=${hasUserid} #password=${hasPassword} #submit_button=${hasSubmit}`);

  if (!hasUserid || !hasPassword) {
    console.log('Could not find standard login fields. Dumping HTML for inspection.');
    const html = await page.content();
    fs.writeFileSync(path.join(OUTPUT_DIR, 'login-page.html'), html);
    await browser.close();
    throw new Error('Login form not found - site structure may have changed. See output/login-page.html');
  }

  if (CHECK_ONLY) {
    console.log('CHECK_ONLY mode: login page loads OK. Exiting without logging in.');
    const html = await page.content();
    fs.writeFileSync(path.join(OUTPUT_DIR, 'login-page.html'), html);
    await browser.close();
    return;
  }

  const userid = process.env.NEO_USERID;
  const password = process.env.NEO_PASSWORD;
  if (!userid || !password || userid.includes('your_user_id')) {
    await browser.close();
    throw new Error('Missing credentials. Copy .env.example to .env and set NEO_USERID and NEO_PASSWORD.');
  }

  console.log(`Logging in as ${userid} ...`);
  await page.fill('#userid', userid);
  await page.fill('#password', password);

  // The form uses ajax_submit_login(). Click submit and wait for navigation / dashboard.
  await Promise.all([
    page.locator('#submit_button').click(),
    page.waitForLoadState('networkidle', { timeout: 30000 }).catch(() => {}),
  ]);

  await page.waitForTimeout(3000);
  await page.screenshot({ path: path.join(OUTPUT_DIR, '03-after-login.png') });

  const afterUrl = page.url();
  console.log('URL after login:', afterUrl);

  // Detect login failure: still on login page or error alert visible
  const alertText = await page.locator('#alerts:visible, .alert_block.error:visible').allTextContents().catch(() => []);
  if (alertText.length && alertText.join(' ').trim()) {
    console.log('Login alert:', alertText.join(' | '));
  }
  if (afterUrl.includes('/log_in')) {
    console.log('Still on login page - login likely failed. Check output/03-after-login.png');
    const html = await page.content();
    fs.writeFileSync(path.join(OUTPUT_DIR, 'after-login.html'), html);
    await browser.close();
    throw new Error('Login failed. Verify credentials or complete Google SSO manually with HEADLESS=false.');
  }

  // Save session for reuse
  await context.storageState({ path: 'auth.json' });
  console.log('Saved session to auth.json');

  // --- Discover courses / classes ---
  // NEO LMS dashboards vary by role. Collect candidate links generically.
  console.log('Discovering courses...');
  const links = await page.evaluate(() => {
    return Array.from(document.querySelectorAll('a[href]')).map(a => ({
      text: (a.innerText || '').trim().slice(0, 120),
      href: a.getAttribute('href'),
    })).filter(l => l.href);
  });

  const courseLinks = links.filter(l =>
    /course|class|lesson|student|dashboard|main/i.test(l.href) && l.text.length > 0
  ).slice(0, 100);

  console.log(`Found ${links.length} total links, ${courseLinks.length} course-like links`);
  fs.writeFileSync(
    path.join(OUTPUT_DIR, 'links.json'),
    JSON.stringify({ url: afterUrl, totalLinks: links.length, courseLinks, allLinks: links.slice(0, 500) }, null, 2)
  );

  // Try to visit each distinct course link and dump its lesson structure
  const courses = [];
  const seen = new Set();
  for (const l of courseLinks.slice(0, 20)) {
    let abs = l.href.startsWith('http') ? l.href : new URL(l.href, BASE_URL).href;
    if (seen.has(abs) || !abs.startsWith(BASE_URL)) continue;
    seen.add(abs);
    try {
      console.log(`Visiting: ${l.text} -> ${abs}`);
      await page.goto(abs, { waitUntil: 'domcontentloaded', timeout: 30000 });
      await page.waitForTimeout(2000);
      const data = await page.evaluate(() => {
        const lessonLinks = Array.from(document.querySelectorAll('a[href]')).map(a => ({
          text: (a.innerText || '').trim().slice(0, 150),
          href: a.getAttribute('href'),
        })).filter(x => x.text && x.href);
        return {
          title: document.title,
          h1: Array.from(document.querySelectorAll('h1,h2')).map(h => h.innerText.trim()).slice(0, 20),
          lessonLinks: lessonLinks.slice(0, 200),
        };
      });
      courses.push({ name: l.text, url: abs, ...data });
    } catch (e) {
      console.log(`  failed: ${e.message}`);
    }
  }

  fs.writeFileSync(path.join(OUTPUT_DIR, 'courses.json'), JSON.stringify(courses, null, 2));
  console.log(`Saved ${courses.length} course pages to output/courses.json`);

  const fullHtml = await page.content();
  fs.writeFileSync(path.join(OUTPUT_DIR, 'dashboard.html'), fullHtml);

  await browser.close();
  console.log('Done. Check ./output/ for screenshots and JSON.');
}

module.exports = { scrapeDiscover };

if (require.main === module) {
  scrapeDiscover().catch(e => {
    console.error('ERROR:', e.message);
    process.exit(1);
  });
}
