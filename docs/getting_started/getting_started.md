# Getting Started

This guide takes you from a fresh clone to a fully working local MarketLens environment: database, backend API, MCP server, frontend, ThunderID (identity provider) and the crawler.

> **Note on ThunderID:** this guide configures ThunderID **manually through its console** (Section 6), so there are no config files to import.

---

## 1. Overview

| Service | Container | URL / Port | Purpose |
| :--- | :--- | :--- | :--- |
| Database (PostgreSQL 16) | `postgres_db` | `localhost:5432` | Stores all data. Schema and seed data are loaded automatically on first start. |
| Backend API (Go) | `go_backend_api` | `http://localhost:8080` | REST API used by the Frontend and the Crawler. |
| Backend MCP (Go) | `go_backend_mcp` | `http://localhost:9090/mcp` | MCP server used by AI assistants. |
| Frontend (Next.js) | `nextjs_app` | `http://localhost:3000` | The web application. |
| ThunderID | `thunder` | `https://thunder:8090` | Identity & Access Management (sign-in, tokens, JWKS). |
| Crawler (Python) | `python_crawler` | none | Scrapes job portals. Runs on demand (cron-style), not as a long-lived service. |

Authentication is handled entirely by ThunderID, so **the application will not work end to end until ThunderID is configured** (Section 6).

---

## 2. Prerequisites

- **Git**
- **Docker** with **Docker Compose v2** (Rancher Desktop or Docker Desktop). Check with `docker compose version`.
- **OpenSSL** (to generate a secret). It is preinstalled on macOS and most Linux distributions.
- Free ports: `3000`, `5432`, `8080`, `8090`, `9090`.
- A **DeepSeek API key** (or any OpenAI-compatible chat-completions provider) for the LLM used by the ingestion pipeline.
- *(Optional)* A Gmail account with an app password if you want ThunderID to send password-recovery emails, and an SMTP server if you want the crawler to send failure alerts.

---

## 3. Clone the repository

```bash
git clone https://github.com/TVECLK/MarketLens.git
cd MarketLens
```

All commands below are run from the repository root unless stated otherwise.

---

## 4. Map the `thunder` hostname

ThunderID is addressed as `https://thunder:8090` both **inside** the Docker network (by the backend, frontend server and crawler) and **from your browser** (during sign-in). Inside Docker the name resolves automatically; for your browser you must map it to your machine.

Add this line to your hosts file:

```
127.0.0.1   thunder
```

- **macOS / Linux:** `sudo nano /etc/hosts`
- **Windows:** edit `C:\Windows\System32\drivers\etc\hosts` as Administrator

Verify with `ping thunder` — it should answer from `127.0.0.1`.

---

## 5. Configure environment variables

Each service reads its own `.env` file. Copy each example file and then edit it.

```bash
cp engineering/backend/.env.example   engineering/backend/.env
cp engineering/frontend/.env.example  engineering/frontend/.env
cp engineering/crawler/.env.example   engineering/crawler/.env
cp engineering/thunder/.env.example   engineering/thunder/.env
```

### 5.1 Backend — `engineering/backend/.env`

| Variable | What to set |
| :--- | :--- |
| `DB_USER`, `DB_PASSWORD`, `DB_NAME` | Database credentials. The defaults work for local development; change the password if you like. |
| `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB` | **Must match** the three `DB_*` values above. The Postgres container uses these to create the database. |
| `DB_HOST`, `DB_PORT` | Keep `postgres_db` / `5432` for Docker Compose. (The compose service is named `database`, its container is `postgres_db`.) |
| `THUNDER_BASE_URL`, `THUNDER_ISSUER` | Keep `https://thunder:8090`. The issuer must match the `iss` claim ThunderID puts in tokens. |
| `THUNDER_AUDIENCE` | Keep `https://tvec.gov.lk`. This is the **identifier of the API resource server** you create in ThunderID (Section 6.2). The two must be identical. |
| `THUNDER_INSECURE_TLS` | Keep `true` locally (ThunderID uses a self-signed certificate). |
| `MCP_PUBLIC_BASE_URL`, `MCP_RESOURCE_ID` | Keep `http://localhost:9090` and `http://localhost:9090/mcp`. `MCP_RESOURCE_ID` must equal the **identifier of the MCP resource server** you create in ThunderID (Section 6.3); the MCP server uses it as the expected token audience. Both are required by the MCP server, and `MCP_PUBLIC_BASE_URL` is validated at start-up: it must be an absolute `http(s)` URL with **no trailing slash**, query, fragment or credentials. |
| `LLM_API_KEY` | **Required for the API.** The backend API refuses to start without a valid LLM configuration. (The MCP server still starts without it, but newspaper-vacancy submission is then disabled.) Use your DeepSeek (or compatible) API key. |
| `LLM_API_URL`, `LLM_MODEL` | Defaults point at DeepSeek's `deepseek-chat`. Change only if you use another provider. |
| `INGESTION_DEDUP_THRESHOLD` | Similarity threshold (0–1) for duplicate detection. Default `0.65`. |
| `INGESTION_METADATA_CACHE_TTL_MINUTES` | How long the ingestion pipeline caches classification metadata. Default `30`. |
| `DB_SSLMODE`, `DB_TIMEZONE`, `DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME_MINUTES`, `DB_CONN_MAX_IDLE_TIME_MINUTES` | Optional connection tuning; the defaults in `.env.example` are used when unset. |
| `PORT` | Port of the REST API inside the container. Default `8080` (the MCP server always listens on `9090`). |
| `GIN_MODE` | `debug` or `test` enable Gin's own modes; **any other value, or none, means release mode**. |
| `CRAWLER_API_URL` | Present in `.env.example` but **not read by any current code**. Safe to leave as is. |

### 5.2 ThunderID — `engineering/thunder/.env`

| Variable | What to set |
| :--- | :--- |
| `ADMIN_USERNAME`, `ADMIN_PASSWORD` | Credentials of the ThunderID **console administrator** (default `admin` / `1234`). Change the password for anything other than a throwaway local setup. |
| `SMTP_PASSWORD` | The app password for the SMTP account configured in `engineering/thunder/deployment.yaml`. Only needed for password-recovery emails; leave empty if you don't use them. |

### 5.3 Frontend — `engineering/frontend/.env`

Leave the ThunderID-related values **blank/placeholder for now** — you will fill them in after Section 6, because the client IDs and application ID are generated by *your* ThunderID instance. Values named `NEXT_PUBLIC_*` are build-time values and are applied differently from the rest; read the note in Section 7 before changing them.

| Variable | What to set |
| :--- | :--- |
| `NEXT_PUBLIC_API_BASE_URL` | Keep `/api/v1`. |
| `BACKEND_API_URL` | Keep `http://backend:8080`. |
| `NEXT_PUBLIC_THUNDERID_BASE_URL` | Keep `https://thunder:8090`. |
| `NEXT_PUBLIC_THUNDERID_APPLICATION_ID` | **From Section 6.4** — the application's ID. |
| `NEXT_PUBLIC_THUNDERID_CLIENT_ID` | **From Section 6.4** — the application's client ID. |
| `THUNDERID_CLIENT_SECRET` | **From Section 6.4** — the application's client secret. |
| `THUNDERID_SECRET` | Random string used to sign the session. Generate with `openssl rand -base64 32`. |
| `NEXT_PUBLIC_THUNDERID_AFTER_SIGN_IN_URL` | Keep `http://localhost:3000/auth`. Must be registered as a redirect URI in ThunderID. |
| `NODE_TLS_REJECT_UNAUTHORIZED` | Keep `0` locally (accepts ThunderID's self-signed certificate). **Never use `0` in production.** |

### 5.4 Crawler — `engineering/crawler/.env`

| Variable | What to set |
| :--- | :--- |
| `BACKEND_URL` | Keep `http://backend:8080/api/v1/crawler`. |
| `THUNDER_BASE_URL` | Keep `https://thunder:8090`. |
| `THUNDER_CLIENT_ID` | **From Section 6.5** — the crawler application's client ID. |
| `THUNDER_CLIENT_SECRET` | **From Section 6.5** — the crawler application's client secret. |
| `THUNDER_RESOURCE` | Keep `https://tvec.gov.lk` (the API resource-server identifier). |
| `THUNDER_INSECURE_TLS` | Keep `true` locally. |
| `MAX_JOB_FAILURE_RATIO`, `MIN_JOBS_FOR_FAILURE` | A crawl run is treated as failed when more than this share of jobs (after at least the minimum count) fail. Defaults `0.2` / `20`. |
| `ALERT_EMAILS_ENABLED`, `SMTP_*`, `ALERT_FROM_EMAIL`, `ALERT_RECIPIENTS` | Failure-alert emails. If `SMTP_HOST` is empty, alert emails are silently skipped, so you can leave these blank locally. |
| `APP_NAME`, `DASHBOARD_URL` | Shown in alert emails. |

---

## 6. Set up ThunderID manually

ThunderID needs: (1) a place to hold the users, (2) two **resource servers** that define the permissions (scopes) the backend checks, (3) two **applications** (the web app and the crawler), (4) **roles** that grant permissions, and (5) at least one **user**.

The exact wording of menu items can differ slightly between ThunderID versions; see the [ThunderID documentation](https://thunderid.dev/docs/) if a screen looks different from what is described here.

### 6.1 Start ThunderID

ThunderID must be initialised once (it generates its TLS certificate, signing keys and secrets into Docker volumes) and then started.

```bash
# One-time initialisation (creates certificates, keys and the admin account)
docker compose --profile setup run --rm thunder-setup

# Start ThunderID
docker compose up -d thunder
```

Open **https://thunder:8090/console**. Your browser will warn about the self-signed certificate — accept it (this is expected locally). Sign in with `ADMIN_USERNAME` / `ADMIN_PASSWORD` from `engineering/thunder/.env`.

> Accepting the certificate warning for `https://thunder:8090` in your browser is also required before sign-in from the frontend will work.

### 6.2 Create the "MarketLens API" resource server

This defines every permission the Go API checks.

1. In the console, go to **Resource Servers** → **Create**.
2. Name: `MarketLens API`
3. **Identifier: `https://tvec.gov.lk`** (must equal `THUNDER_AUDIENCE` and the crawler's `THUNDER_RESOURCE`).
4. Delimiter: `:`
5. Add the **resources and actions** below. A permission (scope) is `<resource>:<action>`.

**Reference-data resources — each has the actions `create`, `update`, `delete`:**

`employment-sectors`, `experiences`, `education-levels`, `formalities`, `genders`, `vocational-educations`, `major-groups`, `sub-major-groups`, `minor-groups`, `unit-groups`, `occupation-groups`, `industry-sectors`, `industry-divisions`, `industry-groups`, `industry-classes`, `industry-sub-classes`

**Data-sources resource:**

| Resource | Actions |
| :--- | :--- |
| `sources` | `read`, `create`, `update`, `delete` |

**Crawler resource:**

| Resource | Actions |
| :--- | :--- |
| `crawler` | `runs`, `complete`, `batch-save`, `reconcile`, `sources` |

> These five are exactly the crawler endpoints the backend protects (`POST /crawler/runs`, `POST /crawler/runs/:id/complete`, `POST /crawler/jobs/batch-save`, `POST /crawler/jobs/reconcile`, `GET /crawler/sources`). Older exports also defined `crawler:lookup` and `crawler:batch-update`, but no current endpoint checks them.

**Page-access permissions** (the frontend uses these to decide which admin pages a user can open):

| Resource | Actions |
| :--- | :--- |
| `kpis` | `access` |
| `datasource` | `access` |

> The frontend requests every one of these scopes at sign-in, and the backend rejects any admin call whose token lacks the exact scope (`403 missing required scope: …`). A typo in a handle (for example `industry-sub-class` instead of `industry-sub-classes`) shows up as a 403 for that one feature.

### 6.3 Create the "MarketLens MCP" resource server

1. **Resource Servers** → **Create**.
2. Name: `MarketLens MCP`
3. **Identifier: `http://localhost:9090/mcp`** (must equal `MCP_RESOURCE_ID` in the backend `.env`).
4. Type: **MCP** (if the console offers a type selector).
5. Add one permission: `submit-newspaper-vacancies`.

### 6.4 Create the web application (Frontend)

1. **Applications** → **Create** → choose a **Next.js / full-stack** (server-side web) application.
2. Name: `MarketLens`.
3. Enable the **authorization code** and **refresh token** grants, with **PKCE** required.
4. Token endpoint authentication: **client secret (basic)**. Make sure it is a **confidential** client (not public).
5. **Redirect URIs:** `http://localhost:3000` and `http://localhost:3000/` (add `http://localhost:3000/auth` as well, because that is `NEXT_PUBLIC_THUNDERID_AFTER_SIGN_IN_URL`).
6. **Post-logout redirect URI:** `http://localhost:3000/`.
7. **Default audience** of the access token: `https://tvec.gov.lk`.
8. ID-token / user-info attributes: `email`, `given_name`, `family_name`, `name`, `picture`, `roles`.
9. Select a sign-in flow that asks for **username and password**. (Registration is not used; users are created by an administrator.)
10. **Enable password recovery** (optional, but without it users cannot reset a forgotten password): on the application's **Flows** tab, turn on the **Recovery Flow** toggle and select a recovery flow (for example ThunderID's *Default Recovery Flow*). Recovery e-mails are sent through the SMTP account in `engineering/thunder/deployment.yaml`, so `SMTP_PASSWORD` in `engineering/thunder/.env` must be set (Section 5.2), and the user's e-mail address must be valid. The sign-in flow you selected in step 9 also needs a "Forgot password?" link that starts the recovery flow; if it has none, the user has no way to reach recovery from the login page.
11. Allowed user types: the types your users will have (see Section 6.7).
12. Save, then copy:
    - **Application ID** → `NEXT_PUBLIC_THUNDERID_APPLICATION_ID`
    - **Client ID** → `NEXT_PUBLIC_THUNDERID_CLIENT_ID`
    - **Generate a client secret** → `THUNDERID_CLIENT_SECRET`

   Put these three in `engineering/frontend/.env`. The secret is shown only once; if you lose it, generate a new one.

### 6.5 Create the machine-to-machine application (Crawler)

1. **Applications** → **Create** → choose a **backend / machine-to-machine** application.
2. Name: `MarketLens Crawler`.
3. Grant type: **client credentials** only.
4. Token endpoint authentication: **client secret (basic)**.
5. **Default audience:** `https://tvec.gov.lk`.
6. Save, copy the **Client ID** → `THUNDER_CLIENT_ID` and **generate a client secret** → `THUNDER_CLIENT_SECRET` in `engineering/crawler/.env`.

### 6.6 Create roles

Roles bundle permissions. A user (or application) receives the permissions of the roles assigned to it.

**Role `Crawler`** — assign it to the **`MarketLens Crawler` application** (assignment type: *application*). Permissions on *MarketLens API*:

`crawler:runs`, `crawler:complete`, `crawler:batch-save`, `crawler:reconcile`, `crawler:sources`

**Role `TVEC Admin`** — assign it to your admin user(s) (assignment type: *user*). Permissions on *MarketLens API*:

- every `create`, `update`, `delete` permission of every reference-data resource from Section 6.2,
- `sources:read`, `sources:create`, `sources:update`, `sources:delete`,
- `kpis:access` and `datasource:access`,
- and (optionally) the `crawler:*` permissions, only if admins should also call the crawler endpoints directly. They are not needed for the UI.

Also grant it, on *MarketLens MCP*: `submit-newspaper-vacancies`.

> A user needs **at least one of** `kpis:access` / `datasource:access`, otherwise the frontend signs them out with an "access denied" page. Give users only the page scopes and CRUD scopes they actually need — for example a read-only data-sources viewer would get `datasource:access` and `sources:read` only.

### 6.7 Create a user

1. **Users** (or **User Types** first, if your instance has none) — make sure a user type exists that is allowed on the `MarketLens` application (for example `Staff`, with `username`, `email`, `given_name`, `family_name` and `password`).
2. **Create user**: set a username, e-mail and password.
3. Assign the **`TVEC Admin`** role to the user.

---

## 7. Start the application

With the ThunderID values from Section 6 now in the frontend and crawler `.env` files, start everything:

```bash
docker compose up --build
```

This builds and starts the database, backend API, MCP server, frontend and ThunderID. The crawler is **not** started by this command.

- On the **first** start, Postgres runs three scripts automatically, in order (the backend waits until the database is healthy, so allow about a minute):
  1. `schema.sql` — tables and enums,
  2. `seed.sql` — the occupation (SLSCO) and industry (SLSIC) hierarchies, KPI reference data and the **data sources** (`ikman`, `xpressjobs`, `topjobs`, `rooster`, `governmentjobs` as *auto*; `daily news`, `lankadeepa` as *manual* for newspaper uploads),
  3. `seed_mock_data.sql` — sample vacancies so the dashboards show data before any crawl.
- Add `-d` to run in the background: `docker compose up --build -d`.
- The first build is slow: the crawler image downloads Chromium (Playwright) and Tesseract OCR, and the frontend image runs `npm ci` and a production build.

> **When `.env` changes take effect.** Containers read their `.env` file when they are **created**, so after editing the backend or crawler `.env`, recreate the service: `docker compose up -d --force-recreate backend backend-mcp`.
>
> The frontend has two kinds of values:
>
> - **Runtime values** — `THUNDERID_CLIENT_SECRET`, `THUNDERID_SECRET`, `BACKEND_API_URL`, `NODE_TLS_REJECT_UNAUTHORIZED`. They are read when the container starts, so `docker compose up -d --force-recreate frontend` is enough.
> - **Build-time values** — everything named `NEXT_PUBLIC_*` (`NEXT_PUBLIC_THUNDERID_CLIENT_ID`, `NEXT_PUBLIC_THUNDERID_BASE_URL`, `NEXT_PUBLIC_THUNDERID_APPLICATION_ID`, `NEXT_PUBLIC_THUNDERID_AFTER_SIGN_IN_URL`, `NEXT_PUBLIC_API_BASE_URL`). Next.js inlines these while it builds the app. The frontend image build does **not** currently receive `engineering/frontend/.env` (the file is excluded by `.dockerignore`, and `Dockerfile.frontend` declares no build arguments), so neither recreating nor rebuilding the container is guaranteed to apply a changed `NEXT_PUBLIC_*` value. **Known limitation.**
>
> After setting or changing a `NEXT_PUBLIC_*` value, confirm it took effect: click sign-in and check that the ThunderID address in the browser contains your client ID (`client_id=…`). If it is empty or an old value, run the frontend on your machine instead of in Docker (Section 12), where `npm run dev` reads `engineering/frontend/.env` directly, until the image build is changed to pass these values.

---

## 8. Verify the setup

1. **Frontend:** open <http://localhost:3000>. The public dashboards should load with the seeded data.
2. **Sign-in:** use the sign-in action. You are redirected to `https://thunder:8090`, you enter your username/password, and you land back on the app. A user with `kpis:access` ends up on the KPI admin pages, one with `datasource:access` on **Data Sources**.
3. **Backend API:**
   - `curl http://localhost:8080/healthz` and `curl http://localhost:8080/readyz` (liveness / readiness; `readyz` also checks the database).
   - `curl http://localhost:8080/api/v1/genders` — list endpoints for reference data are **public** and should return JSON.
   - `curl -i -X POST http://localhost:8080/api/v1/genders` — writes need a token and should return `401`.
4. **Frontend health:** `curl http://localhost:3000/api/healthz` should return `{"status":"ok"}`.
5. **MCP:** <http://localhost:9090/mcp> should respond (an unauthenticated request is answered with `401` pointing at ThunderID — that is expected; see Section 10).

---

## 9. Run the crawler

The crawler runs once and exits; schedule it (cron / Kubernetes CronJob) for regular runs. To run it manually:

```bash
docker compose --profile crawler run --rm crawler
```

What happens: the crawler requests a token from ThunderID (client credentials), starts a run, scrapes each configured portal (Ikman, Rooster, Xpress, Top Jobs, Government Jobs), and sends the parsed postings to the backend ingestion pipeline, which de-duplicates, extracts structure with the LLM, classifies, and stores them. Watch progress in the container output and in the backend logs (`docker compose logs -f backend`).

Prerequisites checklist before the first run:

- `THUNDER_CLIENT_ID` / `THUNDER_CLIENT_SECRET` are set and the `Crawler` role is assigned to the crawler application,
- `LLM_API_KEY` is set in the **backend** `.env` (the LLM is used by the backend, not the crawler),
- the data sources are active — they are seeded as active, and can be switched on/off or renamed from the **Data Sources** page. The crawler asks the backend which sources are active and crawls only those; if none are active it exits without crawling.

The first image build is large (Chromium and Tesseract); later runs reuse it. The process exits with a non-zero code if no crawler completes successfully, which is what a scheduler uses to detect a failed run.

---

## 10. Connect an MCP client

The MCP server runs at **`http://localhost:9090/mcp`** and is protected by ThunderID. It uses **Dynamic Client Registration (DCR)**, so an MCP client registers itself with ThunderID automatically the first time it connects — you do not create an application for it by hand. ThunderID's DCR is enabled in `engineering/thunder/deployment.yaml`.

1. Add `http://localhost:9090/mcp` as a remote MCP server in your MCP-capable client.
2. The client opens a ThunderID sign-in; sign in with a user that holds the `submit-newspaper-vacancies` permission on *MarketLens MCP* (the `TVEC Admin` role from Section 6.6).
3. The assistant can then submit job postings extracted from scanned newspapers; they enter the same ingestion pipeline as crawled jobs.

See [Connect your MCP server with ThunderID](https://thunderid.dev/docs/getting-started/connect-your-mcp/python/) for details.

---

## 11. Everyday commands

| Task | Command |
| :--- | :--- |
| Start everything | `docker compose up -d` |
| Rebuild after code changes | `docker compose up -d --build` |
| Follow logs of one service | `docker compose logs -f backend` (also `backend-mcp`, `frontend`, `thunder`, `database`) |
| Run the crawler | `docker compose --profile crawler run --rm crawler` |
| Stop (keep data) | `docker compose down` |
| Stop and **wipe all data** (database **and** ThunderID) | `docker compose down -v` |

> `docker compose down -v` deletes the Docker volumes `pgdata` *and* `thunderid-data/certs/secrets`. After that you must repeat Section 6 (including generating new client secrets), and the database seed scripts run again.

The seed scripts only run when the database volume is empty. To re-seed the database only: `docker compose down`, then `docker volume rm <project>_pgdata`, then start again.

---

## 12. Developing without Docker (optional)

Handy when you are changing code and want fast feedback. Keep the **database and ThunderID** running in Docker (`docker compose up -d database thunder`), and run the service you are editing on your machine.

| Tool | Version used by the images / CI |
| :--- | :--- |
| Go | 1.26 |
| Node.js | 20 (Next.js 16) |
| Python | 3.11 |

Project layout:

| Path | Contents |
| :--- | :--- |
| `engineering/backend` | Go service. `cmd/api` (REST) and `cmd/mcp` (MCP) are two separate binaries; `internal/` holds `api`, `auth`, `ingestion`, `llm`, `mcpserver`, `repositories`, `service`; `sql/` holds the schema and seeds; `openapi.yaml` documents the REST API. |
| `engineering/frontend` | Next.js app (`app/`, `components/`, `lib/`, `proxy.ts` for route protection). |
| `engineering/crawler` | Python crawler (`crawlers/` one per portal, `parsers/`, `utils/`, `main.py`). |
| `engineering/thunder` | ThunderID `deployment.yaml` and its `.env`. |

When running a service on your host instead of in Docker, hostnames that only exist inside the Docker network must be changed in that service's `.env`:

| Service | Change |
| :--- | :--- |
| Backend | `DB_HOST=localhost` (the Postgres port `5432` is published). `THUNDER_*` can stay `https://thunder:8090` thanks to the hosts entry from Section 4. |
| Frontend | `BACKEND_API_URL=http://localhost:8080`. |
| Crawler | `BACKEND_URL=http://localhost:8080/api/v1/crawler`. |

Run each service in its **own terminal**, and start every block from the **repository root** (each block begins with a `cd` that only works from there). The backend reads plain environment variables, so export the values from `engineering/backend/.env` in that shell first; the frontend (Next.js) and the crawler load their own `.env` file.

**Backend REST API** (terminal 1):

```bash
cd engineering/backend
go run ./cmd/api        # REST API on :8080
```

**Backend MCP server** (terminal 2; it is a separate process):

```bash
cd engineering/backend
go run ./cmd/mcp        # MCP server on :9090
```

**Frontend** (terminal 3):

```bash
cd engineering/frontend
npm ci
npm run dev             # http://localhost:3000
```

**Crawler** (terminal 4):

```bash
cd engineering/crawler
python -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
playwright install chromium
python main.py
```

The crawler also needs the Tesseract OCR binary on your machine.

### Tests and checks

These are the same checks the GitHub Actions workflows (`.github/workflows/`) run on every pull request, so run them before you push:

| Service | Commands |
| :--- | :--- |
| Backend | `gofmt -l .` (must print nothing), `go vet ./...`, `go build ./...`, `go test -race -count=1 ./...` |
| Frontend | `npm run lint`, `npm test` (CI also benefits from `npm run typecheck`, which you should run locally) |
| Crawler | `ruff check .`, `ruff format --check .`, `pytest -v` |

---

## 13. Troubleshooting

| Symptom | Likely cause and fix |
| :--- | :--- |
| Browser cannot open `https://thunder:8090` | Missing hosts entry (Section 4), or ThunderID not running — `docker compose ps thunder` and `docker compose logs thunder`. |
| ThunderID container keeps restarting | The one-time setup was skipped. Run `docker compose --profile setup run --rm thunder-setup`, then `docker compose up -d thunder`. |
| Sign-in loops or fails right after the ThunderID login | Redirect URI mismatch. The `MarketLens` application must list `http://localhost:3000`, `http://localhost:3000/` and `http://localhost:3000/auth` exactly. |
| Frontend: `invalid_client` or token exchange error | Wrong `NEXT_PUBLIC_THUNDERID_CLIENT_ID` / `THUNDERID_CLIENT_SECRET`, or the client is configured as *public*. Regenerate the secret and update `THUNDERID_CLIENT_SECRET` (a runtime value: `docker compose up -d --force-recreate frontend`). If the secret is right, the client ID is the likely cause: `NEXT_PUBLIC_THUNDERID_CLIENT_ID` is a build-time value, see the note in Section 7. |
| Frontend: `self-signed certificate` / `fetch failed` to ThunderID | `NODE_TLS_REJECT_UNAUTHORIZED=0` missing in the frontend `.env` (local only). |
| Signed in, but immediately sent to an "access denied" page | The user's role lacks `kpis:access` and `datasource:access`. Add one in the role (Section 6.6), then sign out and in again so a new token is issued. |
| API returns `401 invalid or expired token` | Token `iss` or `aud` does not match the backend. Check that `THUNDER_ISSUER` is `https://thunder:8090` and that the API resource-server identifier in ThunderID is exactly `https://tvec.gov.lk` (the value of `THUNDER_AUDIENCE`). |
| API returns `403 missing required scope: X` | Scope `X` is not defined on the *MarketLens API* resource server, or not in the user's role. Add it, then sign in again. |
| API returns `503 authentication temporarily unavailable` | The backend cannot reach ThunderID to fetch its public keys. Make sure `thunder` is running and `THUNDER_BASE_URL` is correct. |
| Crawler: cannot obtain access token | Wrong `THUNDER_CLIENT_ID` / `THUNDER_CLIENT_SECRET`, or ThunderID unreachable. Confirm the crawler app uses the *client credentials* grant. |
| Crawler: `403` on `/runs`, `/jobs/batch-save` or `/sources` | The `Crawler` role is missing the matching `crawler:*` permission or is not assigned to the crawler application. |
| Crawler runs but no jobs are saved | The LLM call is failing — check `LLM_API_KEY`, `LLM_API_URL`, `LLM_MODEL` in the backend `.env` and `docker compose logs backend`. |
| `go_backend_api` exits immediately with `llm client misconfigured` | `LLM_API_KEY` (or URL/model) is empty. The API will not start without it. |
| `go_backend_api` exits with `auth misconfigured` | `THUNDER_BASE_URL`, `THUNDER_ISSUER` or `THUNDER_AUDIENCE` is empty. |
| `go_backend_mcp` exits with `mcp misconfigured` | `MCP_RESOURCE_ID` / `MCP_PUBLIC_BASE_URL` is missing or malformed (for example a trailing slash on the base URL). |
| MCP client cannot authenticate | `MCP_RESOURCE_ID` must equal the *MarketLens MCP* resource-server identifier, `MCP_PUBLIC_BASE_URL` must be the URL the client actually uses, and DCR must be enabled (it is, in `deployment.yaml`). |
| MCP tool says submission is unavailable | The MCP server started without a valid `LLM_*` configuration; set it and recreate `backend-mcp`. |
| Database container unhealthy / backend cannot connect | `POSTGRES_*` and `DB_*` values differ, or an old `pgdata` volume holds a different password. Fix the values, or reset with `docker compose down -v` (wipes data). |
| Port already in use | Another process uses `3000`, `5432`, `8080`, `8090` or `9090`. Stop it or change the published port in `docker-compose.yml`. |

---

## 14. Further reading

- [Architecture](../architecture/architecture.md)
- [ThunderID documentation](https://thunderid.dev/docs/)
