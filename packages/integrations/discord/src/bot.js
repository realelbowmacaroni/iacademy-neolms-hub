/**
 * Long-lived Discord bot for on-demand slash commands (/pending, /inbox, /status).
 * Run separately from the cycle: `npm --workspace @lms-hub/discord run bot`
 * Requires core API up (CORE_API_URL) — reads serve the SQLite cache, never scrape.
 *
 * Env: DISCORD_BOT_TOKEN (required), DISCORD_APP_ID + DISCORD_GUILD_ID for
 * `npm run register-commands` (guild = instant update during dev).
 */
const path = require('path');
require('dotenv').config();
require('dotenv').config({ path: path.resolve(__dirname, '..', '..', '..', '..', '.env') });
const { Client, GatewayIntentBits } = require('discord.js');
const { dispatch } = require('./commands');

function createClient() {
  const client = new Client({ intents: [GatewayIntentBits.Guilds] });

  client.on('interactionCreate', async (interaction) => {
    if (!interaction.isChatInputCommand()) return;
    try {
      // Defer ephemerally so slow core reads don't hit the 3s interaction timeout.
      await interaction.deferReply({ ephemeral: true });
      const payload = await dispatch(interaction);
      if (payload) await interaction.editReply(payload);
    } catch (e) {
      console.error(`[discord bot] /${interaction.commandName} failed: ${e.message}`);
      try {
        if (interaction.deferred) {
          await interaction.editReply({ content: `❌ Failed: ${String(e.message).slice(0, 1500)}` });
        } else {
          await interaction.reply({ content: `❌ Failed: ${String(e.message).slice(0, 1500)}`, ephemeral: true });
        }
      } catch {}
    }
  });

  return client;
}

if (require.main === module) {
  const token = (process.env.DISCORD_BOT_TOKEN || '').trim();
  if (!token) {
    console.error('[discord bot] DISCORD_BOT_TOKEN not set — exiting.');
    process.exit(1);
  }
  const client = createClient();
  client.once('ready', () => console.log(`[discord bot] logged in as ${client.user.tag}`));
  client.login(token).catch((e) => {
    console.error(`[discord bot] login failed: ${e.message}`);
    process.exit(1);
  });
}

module.exports = { createClient };
