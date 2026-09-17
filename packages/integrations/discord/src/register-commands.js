/**
 * Register slash commands. Guild registration is instant (dev); global takes ~1h.
 * Usage: npm --workspace @lms-hub/discord run register-commands
 * Env: DISCORD_BOT_TOKEN, DISCORD_APP_ID (required), DISCORD_GUILD_ID (optional).
 */
const path = require('path');
require('dotenv').config();
require('dotenv').config({ path: path.resolve(__dirname, '..', '..', '..', '..', '.env') });
const { REST, Routes } = require('discord.js');
const { definitions } = require('./commands');

async function main() {
  const token = (process.env.DISCORD_BOT_TOKEN || '').trim();
  const appId = (process.env.DISCORD_APP_ID || '').trim();
  const guildId = (process.env.DISCORD_GUILD_ID || '').trim();
  if (!token || !appId) {
    console.error('[discord] register-commands needs DISCORD_BOT_TOKEN and DISCORD_APP_ID.');
    process.exit(1);
  }
  const rest = new REST({ version: '10' }).setToken(token);
  if (guildId) {
    await rest.put(Routes.applicationGuildCommands(appId, guildId), { body: definitions });
    console.log(`[discord] registered ${definitions.length} guild commands (guild ${guildId}).`);
  } else {
    await rest.put(Routes.applicationCommands(appId), { body: definitions });
    console.log(`[discord] registered ${definitions.length} global commands (may take ~1h to propagate).`);
  }
}

if (require.main === module) {
  main().catch((e) => {
    // REST 429s include retry_after; surface it plainly.
    console.error(`[discord] register-commands failed: ${e.message}`);
    if (e.retryAfter) console.error(`[discord] retry after ${e.retryAfter}s`);
    process.exit(1);
  });
}

module.exports = { main };
