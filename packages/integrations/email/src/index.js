/**
 * Email integration stub (Phase 0).
 * Inbound parser triggers cache refresh / notion sync in later phases.
 */
async function handleInboundEmail(payload) {
  console.log('[email stub] received inbound payload, no action in Phase 0');
  return { handled: false };
}

module.exports = { handleInboundEmail };
