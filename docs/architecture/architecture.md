# Labour Market Analysis Project — System Architecture

This document explains the end-to-end architecture: how a user's request flows through the system, how authentication and authorization are enforced, how the Backend is organised internally, and how labour market data is collected, classified, and stored.

![MarketLens architecture diagram](./architecture-diagram.png)

---

## 1. Components

| Component | Role |
| :--- | :--- |
| **User** | Anyone using this application's dashboard. |
| **Frontend** | The Next.js UI the user interacts with — dashboards, KPI admin, occupation/industry analysis pages. |
| **MCP Client** | An MCP-connected AI assistant that talks to the Backend's MCP interface, e.g. to submit job postings extracted from scanned newspapers. |
| **Backend Service** | The Go service. Owns all business logic and ingestion, exposes both a REST API and an MCP interface, and is the only component with a direct connection to the Database. See Section 2 for its internal structure. |
| **Database** | PostgreSQL — the system of record for job postings, classification hierarchies, and KPI reference data. |
| **Identity & Access Management (IAM)** | ThunderID. Handles user sign-in, issues access tokens, and publishes the public keys (JWKS) other components use to verify those tokens. |
| **Crawler Service** | The Python service that scrapes external job portals with one crawler per portal, parses the pages, and submits the results to the Backend's Ingestion Service. |
| **Web Portals** | External job websites the Crawler scrapes. |
| **LLM** | Used by the Backend's Ingestion Service to turn unstructured job-ad text into structured fields (employer, role, requirements, etc.) and to classify each posting into the occupation/industry hierarchy. |

---

## 2. Backend Service structure

The Backend is organised in layers:

| Layer | Role |
| :--- | :--- |
| **API** | REST entry point used by the Frontend. |
| **MCP** | MCP entry point used by the MCP Client. |
| **Service** | Business logic for the dashboard, KPI and analysis features. |
| **Ingestion Service** | The pipeline that processes incoming job postings (see below). |
| **Repository** | The data-access layer; the only part of the Backend that talks to the Database. |

The **Ingestion Service** is made up of four parts:

- **Deduplication Checker** — checks each posting against previously-seen postings (MinHash/LSH-based) so the same ad isn't stored twice under different portals or runs.
- **Schema Builder** — uses the LLM to extract unstructured ad text into the application's structured schema (employer, role, location, description, and the KPI fields).
- **Industry Classifier** — classifies the posting into the correct industry hierarchy node.
- **Occupation Classifier** — classifies the posting into the correct occupation hierarchy node.

---

## 3. Authentication: how a user signs in

```
User → Frontend → IAM ("Sign In")
```

When a user signs in, the Frontend redirects them to IAM. The user authenticates directly against IAM — this application itself never sees or handles the user's password. Once authenticated, IAM establishes a session with the browser and the Frontend knows the user is signed in.

This is deliberately kept separate from the "Access Token" flow described next: signing in proves *who the user is*; requesting an access token is a separate step that proves *what a specific downstream call is allowed to do*.

---

## 4. Authorization: how the Frontend calls the Backend

```
Frontend → IAM ("Request Access Token")
IAM → Frontend ("Access Token")
Frontend → Backend API  (carries that token)
```

Whenever the Frontend needs to call a protected Backend endpoint on behalf of the signed-in user, it uses an access token issued by IAM and scoped to the Backend's resource-server identifier. IAM issues a short-lived token whose audience (`aud`) is the Backend, and whose `scope` claim carries whatever permissions the user's role grants (e.g. `kpis:access`, `genders:update`, `sources:read`). The token is attached to the request to the Backend as a Bearer token.

---

## 5. Token validation: how the Backend verifies a request without calling IAM every time

```
Backend → IAM ("Request jwks")
IAM → Backend ("jwks")
```

Rather than calling IAM synchronously on every single incoming request (which would make IAM a bottleneck and a single point of failure for every API call), the Backend fetches IAM's public signing keys (JWKS) periodically and caches them. When a request arrives with a Bearer token, the Backend checks locally:

1. **Signature** — was this token genuinely signed by IAM's private key, verified against the cached JWKS?
2. **Issuer** — does the token's `iss` claim match this specific IAM instance?
3. **Audience** — does the token's `aud` claim match this Backend's own resource-server identifier? (This stops a token that's valid for some *other* API from being replayed here.)
4. **Scope** — does the token's `scope` claim contain the specific permission this endpoint requires?

Only if all four checks pass does the request reach the actual business logic. This is what lets the Backend authenticate and authorize every request in-process, with no per-request round-trip to IAM.

---

## 6. Machine-to-machine access: how the Crawler authenticates

```
Crawler → IAM ("Request Access Token")
IAM → Crawler ("Access Token")
Crawler → Backend  (carries that token)
```

The Crawler is not a human user — it runs on a schedule with nobody signed in. It follows the same token-request pattern as the Frontend, but as a machine client: it asks IAM for its own access token (scoped to the Backend, carrying whatever permission a scheduled ingestion job needs, e.g. `crawler:runs`, `crawler:batch-save`, `crawler:reconcile`) and attaches it to every call it makes to the Backend's Ingestion Service. The Backend validates this token exactly the same way it validates a user-originated one — the four checks in Section 5 don't distinguish between "a human's request" and "a scheduled job's own request."

---

## 7. Data ingestion: from job posting to structured record

```
Web Portals → Crawler Service
Crawler Service → Backend (Ingestion Service)
Ingestion Service ↔ LLM
Backend (Repository) ↔ Database
```

1. The Crawler Service scrapes each configured portal using a dedicated crawler per source (Ikman, Rooster, Xpress, Top Jobs, Government Jobs). A shared **Parser** turns the scraped pages into a common posting format.
2. The parsed postings are submitted to the Backend's Ingestion Service, which first runs the **Deduplication Checker** so duplicates are dropped before any LLM cost is incurred.
3. For each new posting, the **Schema Builder** calls the LLM to extract the structured fields, and the **Industry Classifier** and **Occupation Classifier** classify it into the correct hierarchy nodes.
4. The Service layer hands the result to the **Repository**, which persists it to the Database and links it to the correct classification hierarchy rows.

Postings sourced from scanned newspapers follow the same pipeline, entering through the MCP interface instead of the Crawler: the MCP Client extracts the listing from the image and sends it to the Backend's **MCP** layer, which passes it to the same Ingestion Service.

---

## 🛠 Tech Stack

| Component | Technology |
| :--- | :--- |
| Database | PostgreSQL |
| Backend | Golang |
| Frontend | Next.js |
| Crawler | Python & Crawl4AI |
| ORM | GORM |
| Local Development | Docker Compose (Rancher) |
