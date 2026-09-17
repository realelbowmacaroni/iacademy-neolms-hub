# Node 22 + Playwright Chromium + better-sqlite3 build tools.
# Proxmox/Docker-host ready: `docker compose up --build -d`
FROM node:22-bookworm-slim

ENV DEBIAN_FRONTEND=noninteractive \
  PLAYWRIGHT_BROWSERS_PATH=/ms-playwright \
  PLAYWRIGHT_SKIP_BROWSER_GC=1 \
  NODE_ENV=production \
  HOST=0.0.0.0 \
  CORE_API_PORT=3031

# better-sqlite3 needs python/make/g++; playwright --with-deps pulls Chromium OS libs.
RUN apt-get update && apt-get install -y --no-install-recommends \
  python3 make g++ ca-certificates \
  && rm -rf /var/lib/apt/lists/*

WORKDIR /app

# Layer-cache manifests first (root + workspaces)
COPY package.json package-lock.json ./
COPY packages/core/package.json ./packages/core/package.json
COPY packages/mcp-server/package.json ./packages/mcp-server/package.json
COPY packages/integrations/discord/package.json ./packages/integrations/discord/package.json
COPY packages/integrations/notion/package.json ./packages/integrations/notion/package.json
COPY packages/integrations/email/package.json ./packages/integrations/email/package.json

RUN npm ci --omit=dev

# Install Chromium + OS deps (cached unless playwright version changes)
RUN npx -y playwright@^1.63.0 install --with-deps chromium

COPY . .

# Ensure runtime dirs exist (compose mounts volumes over these)
RUN mkdir -p /app/output /app/packages/core/data && chown -R node:node /app /ms-playwright

USER node

EXPOSE 3031

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD node -e "fetch('http://127.0.0.1:'+(process.env.CORE_API_PORT||3031)+'/status').then(r=>{if(!r.ok)process.exit(1)}).catch(()=>process.exit(1))"

# Default: internal REST API. Override for one-shot cycle:
#   docker compose run --rm core npm run cycle
CMD ["node", "packages/core/src/api/server.js"]
