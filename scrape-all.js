/**
 * Orchestrator (READ-ONLY): runs todo -> assignments -> notifications -> inbox.
 * Each step is a separate process so failures don't block the rest.
 * NEVER submits anything — all child scrapers run behind the read-only guard.
 *
 * Usage:
 *   node scrape-all.js [--limit=20] [--skip-assignments] [--skip-details]
 */
const { spawnSync } = require('child_process');
const { arg } = require('./lib/util');

const steps = [
  { name: 'todo', cmd: ['node', 'scrape-todo.js'], skipIf: () => false },
  { name: 'assignments', cmd: ['node', 'scrape-assignment.js'], skipIf: () => arg('skip-assignments', false) !== false },
  { name: 'notifications', cmd: ['node', 'scrape-notifications.js'], skipIf: () => false },
  { name: 'inbox', cmd: ['node', 'scrape-inbox.js'], skipIf: () => false },
];

function run(cmd, extraArgs) {
  const full = [...cmd, ...extraArgs];
  console.log(`\n=== RUN ${full.join(' ')} ===`);
  const r = spawnSync(process.execPath, full.slice(1), { stdio: 'inherit', cwd: __dirname, shell: false });
  return r.status ?? 1;
}

function main() {
  const passthrough = [];
  for (const a of process.argv.slice(2)) {
    if (a.startsWith('--limit=')) passthrough.push(a);
    if (a.startsWith('--detail-limit=')) passthrough.push(a);
  }
  if (arg('skip-details', false) !== false) {
    passthrough.push('--details=false');
  }
  let failed = [];
  for (const s of steps) {
    if (s.skipIf()) {
      console.log(`--- SKIP ${s.name} ---`);
      continue;
    }
    const code = run(s.cmd, passthrough);
    if (code !== 0) {
      console.log(`!! step ${s.name} exited with code ${code}`);
      failed.push(s.name);
    }
  }
  if (failed.length) {
    console.error(`\nDone with failures: ${failed.join(', ')}`);
    process.exit(1);
  }
  console.log('\nAll read-only scrapes completed. See ./output/');
}

main();
