const fs = require('fs');
function strip(html) {
  return html.replace(/<style[\s\S]*?<\/style>/gi, '').replace(/<script[\s\S]*?<\/script>/gi, '');
}
for (const f of ['./output/notifications.html', './output/inbox.html']) {
  const html = strip(fs.readFileSync(f, 'utf8'));
  console.log('\n======== ' + f + ' ========');
  // all links with page=
  const pageLinks = [...html.matchAll(/<a[^>]*href="([^"]*(?:page|offset|per_page|limit)[^"]*)"[^>]*>([\s\S]{0,80}?)<\/a>/gi)].slice(0, 20);
  console.log('page-param links:', pageLinks.length);
  for (const m of pageLinks) console.log(' ', m[1].slice(0, 150), '=>', m[2].replace(/\s+/g, ' ').slice(0, 60));
  // any nav with class pagination
  const pag = html.match(/<div[^>]*class="[^"]*pagin[^"]*"[^>]*>[\s\S]{0,2000}/i);
  console.log('pagination div:', pag ? pag[0].replace(/\s+/g, ' ').slice(0, 1000) : 'NONE');
  // links after the table: "more", numbers
  const tableEnd = html.indexOf('</table>');
  console.log('--- after-table chunk ---');
  console.log(html.slice(tableEnd, tableEnd + 4000).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').slice(0, 1500));
  // check for "Select all / Clear / Mark as read" toolbar + filter
  console.log('--- toolbar check ---');
  for (const k of ['Mark as read', 'Filter', 'Clear inbox', 'Configure', 'Select all', 'Unread']) {
    console.log(k, html.includes(k) ? 'YES' : 'no');
  }
}
