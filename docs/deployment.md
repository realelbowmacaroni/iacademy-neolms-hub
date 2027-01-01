# Proxmox Debian VM Deployment Runbook

This runbook covers deploying `iacademy-neolms-hub` on a Debian 12 (Bookworm) VM on Proxmox with:

- **PostgreSQL 16** on an internal-only Docker network (never published to the host).
- **`neolms`** running in a hardened multi-stage container (Go binary + headless Chromium) bound strictly to the VM's Tailscale IP or `127.0.0.1` on port `3031`.
- **Cloudflare Tunnel (`cloudflared`)** configured fail-closed so only `/mcp` and the 6 OAuth 2.1 + PKCE endpoints are reachable publicly, while `/healthz`, `/status`, `/refresh`, and `/api/v1/*` return `404` on the public internet.
- **GitHub Actions CI/CD** publishing images to GHCR and deploying via an ephemeral Tailscale OAuth client + Tailscale SSH.

---

## 1. VM Prerequisites

Provision a Debian 12 (Bookworm) VM on Proxmox (recommended minimum: **2 vCPU, 2–4 GB RAM, 20 GB disk** for headless Chromium + PostgreSQL + cached PDFs).

1. **Create a non-root deploy user:**
   ```bash
   sudo adduser --disabled-password --gecos "" neolms-deploy
   ```

2. **Install Docker Engine and the Docker Compose plugin** (official Docker APT repository):
   ```bash
   sudo apt-get update
   sudo apt-get install -y ca-certificates curl gnupg
   sudo install -m 0755 -d /etc/apt/keyrings
   curl -fsSL https://download.docker.com/linux/debian/gpg | sudo gpg --dearmor -o /etc/apt/keyrings/docker.gpg
   sudo chmod a+r /etc/apt/keyrings/docker.gpg
   echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/debian $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
     | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null
   sudo apt-get update
   sudo apt-get install -y docker-ce docker-ce-cli containerd.io docker-compose-plugin
   sudo usermod -aG docker neolms-deploy
   ```
   Verify as `neolms-deploy`:
   ```bash
   sudo -u neolms-deploy docker compose version
   ```

3. **Install Tailscale with Tailscale SSH enabled:**
   ```bash
   curl -fsSL https://tailscale.com/install.sh | sh
   sudo tailscale up --ssh
   tailscale ip -4   # Note this 100.x.y.z address for HTTP_BIND_ADDR
   ```

4. **Prepare the deployment directory:**
   ```bash
   sudo mkdir -p /opt/iacademy-neolms-hub
   sudo chown neolms-deploy:neolms-deploy /opt/iacademy-neolms-hub
   sudo -u neolms-deploy git clone https://github.com/realelbowmacaroni/iacademy-neolms-hub.git /opt/iacademy-neolms-hub
   ```

5. **GHCR pull authentication (only if the repository/package is private):**
   ```bash
   echo "<GHCR_READ_PAT>" | sudo -u neolms-deploy docker login ghcr.io -u <github-username> --password-stdin
   ```

---

## 2. Environment Configuration (`.env`) & Notion Prerequisite

Create `.env` from `.env.example` and lock down permissions:

```bash
cd /opt/iacademy-neolms-hub
cp .env.example .env
chmod 600 .env
```

Key settings to configure in `.env`:

| Variable | Recommended Value / Notes |
| --- | --- |
| `HTTP_BIND_ADDR` | Set to the VM's **Tailscale IPv4** (`100.x.y.z`) so the internal API and CI `/healthz` check work over Tailscale, or `127.0.0.1` for loopback-only access. **Never set `0.0.0.0`.** |
| `POSTGRES_USER` / `POSTGRES_PASSWORD` / `POSTGRES_DB` | Strong random **URL-safe** password (e.g., `openssl rand -hex 24`; avoid reserved URL characters `@`, `:`, `/`, `#`, `%`, `?` because `docker-compose.yml` interpolates `POSTGRES_PASSWORD` directly into `DATABASE_URL`). `docker-compose.yml` wires `DATABASE_URL` internally to `@postgres:5432`. |
| `SINK_TYPE` | `none` during initial isolated testing; `studyhub` once Notion prerequisites are verified. |
| `MCP_ENABLED` | `true` (automatically enabled when `MCP_PUBLIC_BASE_URL` is set). |
| `MCP_PUBLIC_BASE_URL` | Public HTTPS origin served by Cloudflare Tunnel (e.g., `https://mcp.example.com`). |
| `MCP_OAUTH_APPROVAL_SECRET` | High-entropy secret required to approve OAuth consent requests. |
| `MCP_OAUTH_SIGNING_SECRET` | High-entropy secret used to sign OAuth access/refresh tokens (`openssl rand -hex 32`). |
| `MCP_TRUST_PROXY_HEADERS` | Set to **`true`** when deployed behind `cloudflared` so the MCP rate limiter keys on `CF-Connecting-IP` instead of the tunnel container's internal IP. Keep `false` when not behind a trusted proxy. |
| `COMPOSE_PROFILES` | Set to `tunnel` to manage `cloudflared` automatically with `docker compose up -d`. |

> [!IMPORTANT]
> **Notion Study Hub Schema Prerequisite (`NEO ID`):**
> Before enabling `SINK_TYPE=studyhub`, add a **`rich_text`** property named exactly **`NEO ID`** to all three Study Hub databases (`learning topics`, `school planner`, and `notes`). `StudyHubNotionSink` runs a fail-closed schema preflight on every sync and aborts with zero writes if `NEO ID` is missing on any of the three databases.

---

## 3. First-Time NEO LMS Session Bootstrap (`auth.json`)

Headless containers cannot complete interactive Google SSO. Bootstrap the session once on a local workstation with a display, then copy `auth.json` into the VM's `neolms_data` Docker volume with `0600` permissions:

1. **Sign in locally:**
   ```bash
   go run ./cmd/neolms login --headed --fresh
   # Creates ./data/auth.json with 0600 permissions
   ```

2. **Copy `auth.json` securely to the VM over Tailscale:**
   ```bash
   scp -p ./data/auth.json neolms-deploy@<VM_TAILSCALE_HOST>:/tmp/auth.json
   ```

3. **Import into the `neolms_data` volume and remove the temp file:**
   ```bash
   ssh neolms-deploy@<VM_TAILSCALE_HOST> '
     set -euo pipefail
     cd /opt/iacademy-neolms-hub
     chmod 600 /tmp/auth.json
     docker compose up -d postgres neolms
     docker compose cp /tmp/auth.json neolms:/data/auth.json
     docker compose exec -u root neolms sh -c "chown neolms:neolms /data/auth.json && chmod 600 /data/auth.json"
     rm -f /tmp/auth.json
   '
   ```

4. **Verify session health over Tailscale:**
   ```bash
   curl -fsS "http://<VM_TAILSCALE_IP>:3031/status"
   ```
   If NEO LMS later expires the session or forces a password change, `GET /status` and the MCP `get_sync_status` tool report `degraded_reason: "session_expired"` or `"password_change_required"` while keeping cached Postgres reads online. Repeat steps 1–3 to refresh `auth.json`.

---

## 4. Cloudflare Tunnel (`cloudflared`) Fail-Closed Ingress

1. **Create the active locally-managed tunnel config and credentials:**
   ```bash
   cd /opt/iacademy-neolms-hub
   cp deploy/cloudflared/config.yml.example deploy/cloudflared/config.yml
   chmod 600 deploy/cloudflared/config.yml
   # Copy your locally-managed tunnel credentials JSON to deploy/cloudflared/credentials.json
   chmod 600 deploy/cloudflared/credentials.json
   ```
   Edit `deploy/cloudflared/config.yml` with your tunnel UUID and public `hostname` (`credentials-file` is already `/etc/cloudflared/credentials.json`, mounted read-only by `docker-compose.yml`). Both `config.yml` and `credentials.json` are gitignored.
   > [!NOTE]
   > `docker-compose.yml` runs `cloudflared` in locally-managed mode (`--config /etc/cloudflared/config.yml`, no `TUNNEL_TOKEN`) so the fail-closed ingress rules are enforced from version-controlled config. Token-based remotely-managed tunnels configure ingress in the Cloudflare Zero Trust dashboard and ignore `--config`.

2. **Confirm the fail-closed ingress allowlist:**
   `deploy/cloudflared/config.yml.example` routes **only** these 7 anchored paths to `http://neolms:3031`:
   - `^/mcp$`
   - `^/\.well-known/oauth-protected-resource$`
   - `^/\.well-known/oauth-protected-resource/mcp$`
   - `^/\.well-known/oauth-authorization-server$`
   - `^/oauth/register$`
   - `^/oauth/authorize$`
   - `^/oauth/token$`

   All other paths fall through to `service: http_status:404`.

3. **Start the stack (including `cloudflared`):**
   ```bash
   docker compose --profile tunnel up -d
   ```

4. **Mandatory `curl` Exposure Verification Checklist:**
   Replace `MCP_HOST=https://mcp.example.com` and `TS_HOST=http://<VM_TAILSCALE_IP>:3031`:

   ```bash
   MCP_HOST="https://mcp.example.com"
   TS_HOST="http://<VM_TAILSCALE_IP>:3031"

   # 1. Public MCP & OAuth routes MUST respond:
   curl -sS -o /dev/null -w "oauth-protected-resource: %{http_code}\n"     "${MCP_HOST}/.well-known/oauth-protected-resource"       # Expect 200
   curl -sS -o /dev/null -w "oauth-protected-resource/mcp: %{http_code}\n" "${MCP_HOST}/.well-known/oauth-protected-resource/mcp"   # Expect 200
   curl -sS -o /dev/null -w "oauth-authorization-server: %{http_code}\n"   "${MCP_HOST}/.well-known/oauth-authorization-server"     # Expect 200
   curl -sS -o /dev/null -w "unauth /mcp: %{http_code}\n" -X POST          "${MCP_HOST}/mcp"                                        # Expect 401

   # 2. Internal routes MUST return 404 publicly (fail-closed):
   curl -sS -o /dev/null -w "public /healthz: %{http_code}\n"              "${MCP_HOST}/healthz"                                    # Expect 404
   curl -sS -o /dev/null -w "public /status: %{http_code}\n"               "${MCP_HOST}/status"                                     # Expect 404
   curl -sS -o /dev/null -w "public /refresh: %{http_code}\n" -X POST      "${MCP_HOST}/refresh"                                    # Expect 404
   curl -sS -o /dev/null -w "public /api/v1/courses: %{http_code}\n"       "${MCP_HOST}/api/v1/courses"                             # Expect 404

   # 3. Internal routes MUST remain reachable over Tailscale only:
   curl -sS -o /dev/null -w "tailscale /healthz: %{http_code}\n"           "${TS_HOST}/healthz"                                     # Expect 200
   curl -sS -o /dev/null -w "tailscale /status: %{http_code}\n"            "${TS_HOST}/status"                                      # Expect 200
   ```

---

## 5. GitHub Actions CI/CD Configuration

Two workflows ship in `.github/workflows/`:

- **`ci.yml`** (runs on PRs to `main` and pushes to `main`): runs `go vet`, `go build`, `go test -race -count=1 ./...`, Postgres-backed repository integration tests (`TEST_DATABASE_URL`), and a `Dockerfile` build smoke test (`push: false`).
- **`deploy.yml`** (runs on pushes to `main` and `workflow_dispatch`):
  1. `publish`: runs `go test -race -count=1 ./...`, then builds and pushes `ghcr.io/<owner>/<repo>` tagged `latest` and `sha-<short>`.
  2. `deploy`: runs **only** when repository variable `DEPLOY_ENABLED == 'true'` (so forks and unconfigured repositories never fail on push to `main`). Connects with an ephemeral Tailscale OAuth client (`tag:ci`), runs `docker compose pull && docker compose up -d --remove-orphans` over Tailscale SSH, and verifies `http://${DEPLOY_HOST}:3031/healthz` over Tailscale.

### Tailscale OAuth & ACL Setup

1. In the Tailscale admin console, define `tag:ci` in `tagOwners` and grant `tag:ci` Tailscale SSH access to `neolms-deploy` on the VM plus TCP access to port `3031`.
2. Create an OAuth client with **`devices:core` (write)** and **`auth_keys` (write)** scoped to `tag:ci`.

### GitHub Repository Variables & Secrets

Configure these under **Settings → Secrets and variables → Actions**:

| Name | Type | Description |
| --- | --- | --- |
| `DEPLOY_ENABLED` | Variable | Set to `true` to enable the `deploy` job after `publish`. Leave unset or `false` to disable deploys. |
| `DEPLOY_HOST` | Variable (or Secret) | Tailscale IPv4 (`100.x.y.z`) or MagicDNS hostname of the Proxmox VM. |
| `DEPLOY_USER` | Variable (or Secret) | Non-root SSH user on the VM (e.g., `neolms-deploy`). |
| `DEPLOY_DIR` | Variable (or Secret) | Absolute path to the repo/Compose directory on the VM (e.g., `/opt/iacademy-neolms-hub`). |
| `TS_OAUTH_CLIENT_ID` | Secret | Tailscale OAuth client ID for `tag:ci`. |
| `TS_OAUTH_SECRET` | Secret | Tailscale OAuth client secret for `tag:ci`. |

> [!NOTE]
> The `deploy` health check curls `http://${DEPLOY_HOST}:3031/healthz` from the GitHub runner over Tailscale, which requires `HTTP_BIND_ADDR` in `.env` to be set to the VM's Tailscale IP.

---

## 6. Pre-Production Real AI Client Compatibility Checklist

Before pointing the deployment at production NEO LMS + Notion Study Hub data, run this end-to-end verification against **isolated/mock data first** (`SINK_TYPE=none` and a non-production or seeded database) using your target MCP client (e.g., Claude / ChatGPT / MCP Inspector):

- [ ] **OAuth 2.1 + PKCE Discovery & Dynamic Client Registration (DCR):**
  - Client fetches `/.well-known/oauth-protected-resource` (or `/mcp` variant) and `/.well-known/oauth-authorization-server`.
  - Client registers cleanly via `POST /oauth/register` and initiates `GET /oauth/authorize` with `code_challenge_method=S256`.
- [ ] **Consent Approval & Token Exchange:**
  - Operator completes consent using `MCP_OAUTH_APPROVAL_SECRET`.
  - Client exchanges the authorization code + `code_verifier` at `POST /oauth/token` and receives an access token + refresh token.
- [ ] **Streamable HTTP & Strict `Mcp-Session-Id`:**
  - Client sends `initialize` to `POST /mcp`, persists the returned `Mcp-Session-Id` header, and includes `Mcp-Session-Id` on `notifications/initialized` and all subsequent requests.
  - Requests missing or carrying an unknown `Mcp-Session-Id` after initialization are rejected.
- [ ] **Tool Discovery (`tools/list`):**
  - Client retrieves the full tool list with valid parameter schemas and descriptions.
- [ ] **Read Tools (`mcp:read`):**
  - Execute read tools (`list_courses`, `list_lessons`, `get_lesson_sections`, `list_assessments`, `get_assessment`, `search_lms`, `get_sync_status`) and verify expected data is returned without errors.
- [ ] **Scope Denial (`mcp:read`-only on `trigger_sync`):**
  - Using a token granted only `mcp:read` (without `mcp:sync`), attempt to call `trigger_sync` and confirm the server denies execution without starting a sync run.
- [ ] **Token Expiry & Reconnection:**
  - Temporarily set a short `MCP_OAUTH_TOKEN_TTL` (e.g., `2m`), wait for expiry, verify `/mcp` returns `401` with `WWW-Authenticate`, and confirm the client refreshes via `POST /oauth/token` (or re-authenticates) and resumes normal `Mcp-Session-Id` operation.
- [ ] **Rate-Limit Client IP Attribution:**
  - With `MCP_TRUST_PROXY_HEADERS=true`, verify `CF-Connecting-IP` isolates per-client rate-limit buckets behind Cloudflare Tunnel.
