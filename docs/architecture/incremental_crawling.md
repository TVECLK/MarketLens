# Incremental crawling: implementation plan

**Status:** Final plan
**Scope:** Crawler service (`engineering/crawler`) and backend crawler API (`engineering/backend`)

## 1. Summary

Crawlers will open only ads the backend has not stored yet. A daily run drops from hours
to minutes (about 6 h to under 70 min for ikman, and 7.5–10 h to about 20 min for
topjobs), which makes a daily schedule possible.

**Problem.** Every run opens every live ad's detail page: about 10,000 for ikman and 4,500
for topjobs, even though most were saved on earlier days. Reconciliation counts a job as
still live only if the current run saved it again, so the crawler cannot simply skip ads
it already has.

**Approach.** The crawler reads the listing pages (cheap) and sends each ad's site ID to a
new endpoint, `POST /api/v1/crawler/jobs/seen`. The backend marks the known ads as seen in
this run, which keeps them open, and returns the unknown IDs. The crawler opens only those
and saves them through batch-save, as today. Reconciliation then closes ads that were not
listed, as it does now.

## 2. How it works end to end

The crawler does not need to know any IDs in advance. It reads them from the listing pages
on every run, and the backend's `source_listing` table records which ones it already has.

```mermaid
flowchart LR
    subgraph Crawler
        D["1. Discover<br/>Read listing pages<br/>Collect each ad's ID"]
        C["2. Check in<br/>POST /jobs/seen<br/>500 IDs per call"]
        O["3. Open new ads<br/>Detail page or OCR<br/>Send to batch-save"]
    end
    subgraph Backend
        L["Look up IDs<br/>Known: stamp run ID<br/>Unknown: send back"]
        S["Save new jobs<br/>Job + listing row<br/>Merged ads too"]
        R["4. Reconcile<br/>Close jobs not seen<br/>Delete their listings"]
    end
    D --> C
    C -- all IDs --> L
    L -- unknown IDs --> O
    O -- new jobs --> S
    S --> R
```

Known ads stop at the backend look-up and are never opened again. Only unknown ads go on
to the detail step, and reconciliation closes whatever was not listed.

One ikman ad over its life:

| Day | On the listing pages | Check-in result | Detail page opened | After reconciliation |
|---|---|---|---|---|
| 1 | Yes | Unknown | Yes: saved as a job, plus a listing row | Open |
| 2–29 | Yes | Known: the job gets the run ID | No | Open |
| 30 | No (the employer removed it) | Not sent | No | Closed; listing row deleted |
| 45 | Yes, listed again | Unknown | Yes: saved as a new job | Open |

## 3. Backend: data model

A new `source_listing` table records which site ads the backend already has. It holds one
row per live ad, about 15,000 rows and 2–3 MB, and does not grow over time.

```sql
CREATE TABLE IF NOT EXISTS source_listing (
    source_id   INT    NOT NULL REFERENCES source(id)   ON DELETE CASCADE,
    external_id TEXT   NOT NULL,
    job_post_id BIGINT NOT NULL REFERENCES job_post(id) ON DELETE CASCADE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (source_id, external_id)
);

CREATE INDEX IF NOT EXISTS idx_source_listing_job_post_id
    ON source_listing (job_post_id);
```

Why a separate table instead of an `external_id` column on `meta_data`:

- **Several ads can point at one job.** When batch-save finds a similar job, it updates
  that job instead of saving a new one (the `UpdateDuplicateJob` path in `ingestion.go`). A
  column on `meta_data` has room for only one ID, so the merged ad's ID would be lost. That
  ad would then come back as unknown and be scraped again every day. Common cases are an
  agency posting the same ikman ad for several cities, and one job listed on both topjobs
  and ikman.
- **Rows are almost never updated.** A row is inserted when its job is saved or merged,
  and deleted when reconciliation closes that job. A row is updated only in the rare case
  where an ad comes back while its old row still points at a closed job. Nothing updates
  rows daily, so there are almost no dead row versions for vacuum to clean up.
- **The size stays steady.** About 500 new ads come in per day and about 500 closed ones go
  out.

Changes:

- `backend/sql/schema.sql`: the table and its index, added directly to the schema.
- New model `internal/models/source_listing.go` (`SourceListing`, table name
  `source_listing`).

## 4. Backend: batch-save

Batch-save takes an optional `external_id` and records a listing row whenever it saves or
merges a job. Jobs without one are handled exactly as today, so unmigrated crawlers and
manual uploads through MCP keep working.

1. **Accept the field.** Add an `ExternalID` field (JSON `external_id`, optional) to
   `batchSaveJobInput` (`internal/api/job_post_handler.go`) and to
   `ingestion.RawJobInput`. Trim it, and reject values over 255 characters with a 400 for
   that job.
2. **Already-known fast path.** In `ProcessBatch`, after the crawler-run and source checks
   and before MinHash, look up `(source_id, external_id)` in `source_listing`. If the row
   exists and its job is open, set that job's `crawler_run_id`, then move on. No similarity
   check or LLM call runs. This makes a repeated batch-save harmless, for example after a
   crawl crash or a retried request.
3. **New job.** `SaveOneJob` inserts the listing row inside its existing transaction, after
   the job insert:
   `INSERT … ON CONFLICT (source_id, external_id) DO UPDATE SET job_post_id = excluded.job_post_id`.
   The fast path takes no lock, so two concurrent saves of one ad (a retry sent while the
   original is still in flight) can both miss it. To close that race, the transaction first
   takes `pg_advisory_xact_lock(source_id, hashtext(external_id))`, then looks the ad up
   again. If it is now listed on an open job, that job only gets the run's id and nothing is
   inserted. The lock covers only the database work, not the LLM call, so in a race the
   loser wastes one extraction but writes no second job. Past that check, a conflict means
   the existing row points at a closed job. Pointing it at the new job keeps the ad known.
4. **Merged into an existing job.** `UpdateDuplicateJob` also writes a listing row that
   points at the matched job, with the same upsert. Next time, the seen endpoint will know
   this ad. It takes the same lock and look-up first: if a concurrent save has just listed
   the ad on another open job, that job keeps the listing and gets the run's id, so it is
   not left open with no ad pointing at it.

No change is needed for a closed job's ad that appears again. Reconciliation deletes the
listing row when it closes the job (see §6), so the returning ad is unknown, is scraped,
and is saved as a new job with a new listing row.

## 5. Backend: the seen endpoint

`POST /api/v1/crawler/jobs/seen` marks the ads the backend already has as seen in this
run, and returns the IDs it does not have. It is protected by a new scope,
`crawler:seen`.

Request, at most 1,000 IDs, with the crawler sending 500 per call:

```json
{
  "crawler_run_id": 123,
  "source": "ikman",
  "external_ids": ["warehouse-assistant-colombo-colombo-77", "packing-officer-kurunegala-894"]
}
```

Response:

```json
{ "known": 498, "unknown_ids": ["packing-officer-kurunegala-894"] }
```

Checks, the same as batch-save, done before any write:

| Condition | Status |
|---|---|
| Missing run ID, missing source, empty list, or over 1,000 IDs | 400 |
| Run does not exist or is not RUNNING | 422 |
| Source not registered, or disabled | 422 |
| Database error | 503 (the crawler retries) |

The IDs are trimmed (the same as batch-save) and repeats are dropped. Then, in one
transaction:

```sql
-- 1. Find the IDs listed on an open job
SELECT l.external_id, l.job_post_id
FROM source_listing l
JOIN meta_data m ON m.job_post_id = l.job_post_id
WHERE l.source_id = $1
  AND l.external_id IN ($2, $3, ...)
  AND m.end_date IS NULL;

-- 2. Stamp those jobs with this run, once per job
UPDATE meta_data
SET crawler_run_id = $1
WHERE job_post_id IN (...) AND end_date IS NULL;
```

Every requested ID not found in step 1 is returned as unknown, in the order sent. An ad
listed on a closed job is not found, so it is reported as unknown. Step 1 uses the primary
key, so a chunk of 500 takes a few milliseconds. Several IDs can point to the same job
(merged ads); that job is updated once. `IN` is used instead of a Postgres array so the
same code runs on the SQLite test database.

Files:

- `internal/api/routes.go`: register the route with `auth.RequireScope("crawler:seen")`.
- `internal/api/job_post_handler.go`: the handler and its input type.
- `internal/service/job_post_service.go` and `internal/repositories/job_post_repository.go`:
  a `MarkListingsSeen(ctx, runID, sourceID, ids) (known int, unknown []string, err error)`
  method.
- `openapi.yaml`: the new route.
- ThunderID: add `crawler:seen` to the crawler client, and to the scope string in
  `crawler/utils/thunder_id_client.py`.

## 6. Backend: reconciliation

Reconciliation still closes every open job whose `crawler_run_id` is not the current run.
Incremental crawling does not need any change here to work: the seen endpoint already
treats an ad on a closed job as unknown, and batch-save moves an existing listing row to
the new job. Two improvements are added anyway in `ReconcileStaleVacancies`
(`internal/repositories/job_post_repository.go`):

1. **Delete the closed jobs' listing rows**, in the same transaction, next to the existing
   `lsh_index` delete:

    ```go
    if err := tx.Where("job_post_id IN (?)", stale).Delete(&models.SourceListing{}).Error; err != nil {
        return err
    }
    ```

    This keeps the table at about the number of live ads (~15k rows) instead of keeping a
    row for every ad ever seen (~180k rows a year).

2. **Require the run to be RUNNING.** With check-in, the run ID is the only thing that
   keeps a known ad's job open, so reconciling with a finished or wrong run would close
   jobs that are still listed (and delete their listing rows, forcing a re-scrape). A run
   that is COMPLETED or FAILED is rejected with `409`, and nothing is closed. An unknown
   run is still `404`. Both callers already reconcile before closing their run: the
   crawler's `_finalize_run` and the manual newspaper upload.

The endpoint's request and success response are otherwise unchanged.

## 7. Crawler: shared flow

`BaseJobCrawler` gets a concrete `crawl_jobs` that runs discover → check-in → detail. A
migrated crawler implements only two methods. An unmigrated crawler keeps overriding
`crawl_jobs` as it does today, so the sources can move over one at a time.

```python
@dataclass(frozen=True)
class DiscoveredAd:
    external_id: str
    data: dict          # what fetch_details needs: a URL, listing row fields, ...

class BaseJobCrawler(ABC):
    async def discover(self) -> AsyncIterator[DiscoveredAd]:
        """Read the listing pages (cheap). Calls _mark_page_failure for any page
        it cannot read, as today."""

    async def fetch_details(
        self, ads: list[DiscoveredAd], crawler_run_id: int
    ) -> AsyncIterator[RawJobInput]:
        """Open only these ads (expensive) and yield one job per ad, with
        external_id set."""

    def session(self) -> AsyncContextManager:
        """Optional: a browser shared by both steps. Default: does nothing."""

    async def crawl_jobs(self, crawler_run_id, async_client, thunder_auth) -> CrawlResult:
        async with self.session():
            listed, known, unknown = 0, 0, []
            seen_ids, pending = set(), []
            async for ad in self.discover():
                if ad.external_id in seen_ids:      # e.g. ikman top ads repeat on every page
                    continue
                seen_ids.add(ad.external_id)
                listed += 1
                pending.append(ad)
                if len(pending) >= CHECKIN_CHUNK_SIZE:
                    known += await self._check_in(pending, unknown, ...)
            known += await self._check_in(pending, unknown, ...)
            logger.info(f"{self.source_name}: {listed} listed, {known} known, {len(unknown)} new")

            async for job in self.fetch_details(unknown, crawler_run_id):
                ...  # count, batch and _flush_batch, exactly as today
        return self._finish_crawl(usable_jobs, listed=listed, known=known)
```

Details:

- **`_check_in`** posts the chunk to `/jobs/seen`. It uses the same retry rules as
  `_flush_batch`: 3 attempts, and retries only on 5xx, 429, 408, timeouts and network
  errors. Unknown ads are added to `unknown` and the chunk is cleared. If a chunk still
  fails, it calls `_mark_page_failure("check-in failed for N ads")`. The crawl then counts
  as incomplete and is not reconciled, so its known ads cannot be closed by mistake.
- **Check-in starts while discovery is still running**, once 500 IDs have built up. The
  crawler never holds more than one chunk of unchecked IDs.
- **`_finish_crawl` counts known ads too.** Today it fails a crawl with `usable_jobs == 0`
  (`base_crawler.py`), which would fail every quiet day with no new ads. The new rule fails
  a crawl only when `listed == 0`, meaning no ads were found at all (a layout change). The
  failure-ratio check still applies to the ads that were opened.
- **`RawJobInput`** (`models/raw_job.py`) gets `external_id: Optional[str] = None`.
- **`config.py`** gets `CHECKIN_CHUNK_SIZE` (default 500) and `FORCE_FULL_CRAWL` (default
  false). When `FORCE_FULL_CRAWL` is set, check-in is skipped and every listed ad is opened.
  This checks that every listed ad is stored; it does **not** update stored content.
  Batch-save's fast path only stamps the run for an ad it already has and drops the newly
  scraped fields, so a parser fix applies only to ads saved after it.
- **Logging.** The per-crawler summary in `CrawlerManager._run_crawler` adds listed, known
  and new to the existing attempted, failed and usable counts.

## 8. Crawler: per-source changes

Each crawler already reads its listing pages first, so most of the work is splitting
existing code into `discover` and `fetch_details`. Sources are listed in migration order.

| Order | Crawler | `external_id` | `discover` | `fetch_details` (only for new ads) |
|---|---|---|---|---|
| 1 | topjobs | Job number, e.g. `0001577757` | The listing pages (about 5) over HTTP, through `_parse_listing_html` | Open the ad URL in its own tab, screenshot, OCR |
| 2 | ikman | Ad slug, e.g. `warehouse-assistant-colombo-colombo-77` | The listing-page loop that builds `all_detail_urls` | `arun_many` on the new ads' URLs |
| 3 | governmentjobs | ID in the `image-view.php` link | The listing-page loop | Image page and OCR |
| 4 | xpressjobs | `jobId` from the search API | The `searchJobs` paging loop | `publishedJob?jobId=` call |
| 5 | rooster | Job ID from the search API | Not migrated (see below) | Not migrated |

Notes per crawler:

- **topjobs.** The job number is the third argument of the row's
  `onclick="createAlert(...)"` (the first is only the row's position on the page). The
  crawler takes the `choreo/deployment-test` approach: `discover` fetches the listing
  pages over HTTP, and each row's ad URL is built from its `createAlert` arguments.
  `fetch_details` opens only the new ads, each in a tab of its own, so no row has to be
  clicked. `session()` holds the HTTP client and the browser, and the browser session is
  replaced every `BROWSER_RECYCLE_AFTER` ads or after 5 failures in a row.
- **ikman.** Take the slug from the link path after `/en/ad/`, without any query string.
  `session()` opens the one `AsyncWebCrawler` with today's `BrowserConfig`, including
  `max_pages_before_recycle`, and both steps use it. The total-page count and its failure
  handling stay as they are.
- **governmentjobs and xpressjobs.** These are straight splits of the existing loops.
- **rooster.** Its search results already hold the full details, so there is nothing
  expensive to skip. The smallest change is to keep its current `crawl_jobs` and set
  `external_id` on each job. Batch-save's fast path then handles known jobs without a
  similarity check.

## 9. Edge cases

Every failure the crawler can see leaves the crawl incomplete or the jobs open, so none of
them closes a live job. A failure it cannot see (a site that silently returns fewer ads)
does close the missed jobs, as it does today.

| Case | What happens |
|---|---|
| A listing page fails to load | `_mark_page_failure`, as today. The crawl is incomplete, so reconciliation skips the source. |
| A check-in chunk fails after retries | `_mark_page_failure`. The crawl is incomplete, so no known ad is closed. |
| Check-in or listing pages fail silently (e.g. the site returns half its ads) | Not detected: the missed ads' jobs close, and they are saved again as new jobs on the next good run. The same risk exists today. A safety limit was considered and left out (see §12). |
| Batch-save fails for a new ad | No listing row is written, so the next run reports the ad as unknown and scrapes it again. |
| The crawl crashes after check-in | Reconciliation runs only for crawlers that completed, so nothing is closed. The next run checks in again. |
| A crawl is re-run, or batch-save is retried | The fast path finds the listing row and only stamps the run. No duplicate job is created. |
| A retry runs while the original batch-save is still in flight | Both can miss the fast path. The per-ad advisory lock in `SaveOneJob` makes the second save wait, look again and only stamp the run. No duplicate job is created. |
| The same job is listed under several IDs, on one site or across sites | The similarity check merges them, and each ID gets a listing row that points at the one job. |
| An ad is removed, then listed again | Its listing row was deleted when its job closed, so it is unknown, scraped, and saved as a new job. |
| An ad appears on two listing pages in one sweep (ikman top ads, or page shifts) | `crawl_jobs` drops repeated IDs before check-in. |
| A live ad slips between ikman pages during the 30–60 min sweep | It is not checked in and its job closes. The next day it is unknown and is saved as a new job. This already happens today and is accepted. |
| An employer edits a live ad | The stored copy stays as first scraped. Accepted for now (see §12). |
| A site changes its ID format | All ads look new for one run (a full crawl). The similarity check merges them into the existing open jobs and records the new IDs. No manual action is needed. |
| A source has no new ads today | `listed > 0`, so the crawl completes and is reconciled normally. |

## 10. Rollout

The change ships in small steps. Each step is safe on its own, and nothing changes for a
crawler until it is migrated. Test on Choreo first; production is LGC.

1. **Backend PR.** The schema and model, `external_id` and the fast path in batch-save, the
   seen endpoint, and the reconciliation changes. Add the `crawler:seen` scope to the
   crawler's ThunderID client on both Choreo and LGC.
2. **Crawler shared PR.** `external_id` on `RawJobInput`, the shared flow in
   `BaseJobCrawler`, the new config values and the `_finish_crawl` rule. No crawler is
   migrated yet, so behaviour does not change.
3. **topjobs.** Bring the job-number code over from `choreo/deployment-test`, then migrate.
   This is the biggest saving per ad (popup, screenshot and OCR).
4. **ikman.** The biggest saving overall.
5. **governmentjobs and xpressjobs**, then rooster (only `external_id`, see §8).
6. **First run of each migrated crawler.** The listing table starts empty, so this run
   opens every ad, taking as long as today. The ads merge into existing jobs through the
   similarity check, which records their IDs, so the backend creates almost no new jobs and
   makes almost no LLM calls. Give this run a long time limit, or run one crawler at a
   time.
7. **Daily schedule on LGC.** Switch once two runs in a row on Choreo finish in the expected
   time (see §11).

## 11. Testing

The most important test is that a run which only checks ads in, without re-saving them,
keeps them open and closes the rest.

**Backend**

- Seen endpoint: known open jobs get the run ID, and only unknown IDs come back.
- Seen endpoint: ignores other sources' listings, reports a closed job's ad as unknown, and
  returns 422 for a run that is not RUNNING and for a disabled source.
- Batch-save: a new job with `external_id` gets a listing row, a merged ad gets a listing
  row that points at the matched job, and a repeated save takes the fast path without
  creating a second job.
- Batch-save: a job without `external_id` behaves exactly as today.
- Reconciliation: after a run that only checks ads in, those jobs stay open, unlisted jobs
  close, and their listing rows are deleted. A COMPLETED or FAILED run is rejected and
  closes nothing.

**Crawler**

- `discover()` for each migrated crawler extracts the right IDs from saved listing HTML or
  API responses, kept as test fixtures.
- `crawl_jobs` calls `fetch_details` only with unknown ads, drops repeated IDs, and checks
  in chunks of `CHECKIN_CHUNK_SIZE`.
- A failed check-in chunk makes the crawl incomplete. A crawl with no new ads but
  `listed > 0` completes.
- `FORCE_FULL_CRAWL` skips check-in.

**End to end on Choreo:** two runs a day apart. The second run's log should show mostly
known ads (about 97%), a few hundred new ones, and run times in line with §1. Also check
that the number of open jobs per source stays about the same between the two runs.

## 12. Decisions and follow-ups

| Topic | Decision | Reason |
|---|---|---|
| Where site IDs live | `source_listing` table, many IDs to one job | A column on `meta_data` cannot hold merged ads, which would then be scraped every day |
| Listing table size | Rows are written by batch-save and deleted when their job closes | Stays at about 15k rows; not needed for correctness, only for size |
| Reconciliation safety limit | Not added | It cannot tell a real mass removal from a silent failure, and a skipped source stays skipped until someone steps in. The crawl-incomplete rules already cover visible failures |
| Closed ad listed again | Saved as a new job | Keeps vacancy durations accurate; no conflict with the primary key |
| When a job closes | On the first successful run that does not list it, as today | No grace period |
| `last_seen_at` | Not added | Not needed: `crawler_run_id` already records the last run that saw a job |
| ikman listing sweep | Full sweep every day, no early stop | 30–60 min is affordable, and removed ads are noticed the same day |
| Edited ads | Not re-scraped for now | Needs a way to update a stored job's content; revisit with data |

Follow-ups, not in this release:

- **Edited ads.** Send a hash of each ad's listing summary (title, date, price) with the
  check-in, and re-scrape when it changes. This needs a column on `source_listing` and a
  decision on how an edit updates the stored job.
- **Run metrics.** Store listed, known and new counts per source on the crawler run, not
  only in logs. A sudden drop in "listed" is the earliest sign that a site's layout has
  changed.
