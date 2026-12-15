from abc import ABC
from contextlib import aclosing, nullcontext
from dataclasses import dataclass, field
import logging
from typing import (
    Any,
    AsyncContextManager,
    AsyncIterator,
    Callable,
    Dict,
    List,
    Optional,
    Tuple,
    TypeVar,
)

import httpx
from pydantic import ValidationError

from config import (
    BACKEND_BASE_URL,
    BATCH_SIZE,
    CHECKIN_CHUNK_SIZE,
    FORCE_FULL_CRAWL,
    MAX_JOB_FAILURE_RATIO,
    MIN_JOBS_FOR_FAILURE,
)
from models import RawJobInput
from parsers.base_parser import BaseJobParser
from utils import ThunderAuth, ThunderTokenError

logger = logging.getLogger(__name__)

MAX_RETRIES = 3
RETRYABLE_STATUS_CODES = {500, 502, 503, 504, 429, 408}

# The longest external id
MAX_EXTERNAL_ID_LENGTH = 255

# Whatever a crawler's job stream yields before it is parsed into a RawJobInput
T = TypeVar("T")


@dataclass(frozen=True)
class DiscoveredAd:
    """One ad found on a source's listing pages, before it is opened.

    external_id is the ad's id on the site (an ikman ad slug, a topjobs job
    number, ...). data holds whatever fetch_details needs to open the ad: a URL,
    fields already read from the listing row, and so on."""

    external_id: str
    data: Dict[str, Any] = field(default_factory=dict, compare=False)


class CrawlIncompleteError(Exception):
    """Raised when a crawl can't be trusted to have seen every live job
    (failed pages, too many failed jobs, or no usable jobs). Jobs it did fetch
    are still saved, but its source must not be reconciled for this run."""


@dataclass(frozen=True)
class CrawlResult:
    """What a crawler reports when crawl_jobs finishes without being incomplete.
    The manager only counts a source as successful if it gets one of these."""

    source_name: str
    jobs_attempted: int
    jobs_failed: int
    usable_jobs: int
    ads_listed: Optional[int] = None
    ads_known: int = 0


class BaseJobCrawler(ABC):
    """A crawler for one source.

    A crawler either overrides crawl_jobs completely (it opens every ad, as all
    crawlers did before incremental crawling), or implements discover,
    fetch_details and parse_details and uses the base crawl_jobs, which opens
    only the ads the backend does not have yet."""

    # Every crawler must set this to the source name the backend stores in its
    # `source` table. It is passed on to the crawler's parser.
    SOURCE_NAME: str
    _parser: BaseJobParser

    def __init__(self):
        source_name = getattr(self, "SOURCE_NAME", None)
        if not isinstance(source_name, str) or not source_name.strip():
            raise ValueError(
                f"{type(self).__name__} must define a non-empty SOURCE_NAME"
            )
        self._page_errors: List[str] = []
        self._jobs_attempted = 0
        self._jobs_failed = 0
        self._ads_listed = 0
        self._ads_known = 0

    # Records a page-level failure (a listing/API page that could not be read).
    # The crawl carries on; _finish_crawl raises once at the end.
    def _mark_page_failure(self, reason: str) -> None:
        self._page_errors.append(reason)
        logger.error(reason)

    # Counts jobs the crawler tried to obtain (attempted) and the ones that could
    # not be obtained or saved (failed). One failed job never fails the crawl:
    # only the failure ratio checked in _finish_crawl does.
    def _count_jobs(self, attempted: int = 1, failed: int = 0) -> None:
        self._jobs_attempted += attempted
        self._jobs_failed += failed

    # A job is usable if it has the fields a real posting always has. Empty
    # fields mean the site layout changed under the parser.
    @staticmethod
    def _is_usable(job: RawJobInput) -> bool:
        return bool(job.job_role.strip() and job.description.strip())

    # Call at the end of crawl_jobs with the number of usable jobs parsed and
    # return its result. A crawl is incomplete on any failed page (a failed
    # check-in counts as one), when too large a share of the attempted jobs
    # failed, or when it found nothing; it then raises CrawlIncompleteError
    # instead of returning.
    #
    # "Found nothing" depends on the kind of crawl. A crawler that opens every ad
    # passes only usable_jobs, and finding no usable job means the layout
    # changed. An incremental crawl passes ads_listed: it may open no ad at all
    # on a quiet day when the backend already has every listed ad, so only an
    # empty listing (no ads found on the listing pages) means the layout changed.
    def _finish_crawl(
        self, usable_jobs: int, ads_listed: Optional[int] = None
    ) -> CrawlResult:
        reasons = list(self._page_errors)
        # Nothing was obtained or saved: this holds for crawls of any size, so it is
        # checked before the ratio, which small crawls skip
        if self._jobs_attempted > 0 and self._jobs_failed >= self._jobs_attempted:
            reasons.append(f"all {self._jobs_attempted} jobs failed")
        elif (
            self._jobs_attempted > 0
            and self._jobs_attempted >= MIN_JOBS_FOR_FAILURE
            and self._jobs_failed / self._jobs_attempted > MAX_JOB_FAILURE_RATIO
        ):
            reasons.append(
                f"{self._jobs_failed} of {self._jobs_attempted} jobs failed "
                f"(limit {MAX_JOB_FAILURE_RATIO:.0%})"
            )
        if ads_listed is None:
            if usable_jobs == 0:
                reasons.append("no usable jobs were fetched")
        elif ads_listed == 0:
            reasons.append("no ads were found on the listing pages")
        if reasons:
            raise CrawlIncompleteError(
                f"{self.source_name}: crawl incomplete: {'; '.join(reasons)}"
            )
        return CrawlResult(
            source_name=self.source_name,
            jobs_attempted=self._jobs_attempted,
            jobs_failed=self._jobs_failed,
            usable_jobs=usable_jobs,
            ads_listed=ads_listed,
            ads_known=self._ads_known if ads_listed is not None else 0,
        )

    @property
    def source_name(self) -> str:
        return self.SOURCE_NAME

    # ---------- Incremental crawling ----------
    #
    # A crawler that uses the base crawl_jobs implements these three methods
    # (session is optional). The base crawl_jobs runs them in this order:
    #
    #   1. discover reads the listing pages and yields every ad it finds.
    #   2. The ads are checked in with the backend (/jobs/seen) in chunks of
    #      CHECKIN_CHUNK_SIZE, while discovery is still running. The backend
    #      stamps the ads it already has with this run, so reconciliation keeps
    #      their jobs open, and answers with the ads it does not have.
    #   3. fetch_details opens only those ads; each one is parsed with
    #      parse_details and batch-saved, with its external_id set.

    async def discover(self) -> AsyncIterator[DiscoveredAd]:
        """Reads the listing pages (the cheap part) and yields every ad on them.

        Calls _mark_page_failure for a listing page it cannot read, as crawlers
        do today, so a crawl that missed ads is not reconciled. It does not need
        to drop repeated ads: crawl_jobs does that."""
        raise NotImplementedError(
            f"{type(self).__name__} must implement discover or override crawl_jobs"
        )
        yield  # pragma: no cover  (makes this an async generator)

    async def fetch_details(
        self, ads: List[DiscoveredAd], crawler_run_id: int
    ) -> AsyncIterator[Tuple[DiscoveredAd, Any]]:
        """Opens these ads (the expensive part) and yields (ad, item) for each
        one it fetched, where item is what parse_details turns into a job.

        It counts jobs with _count_jobs as crawlers do today: each ad it tries
        to open is attempted, and one it cannot open is failed and not yielded.
        It is not called when there is no ad to open."""
        raise NotImplementedError(
            f"{type(self).__name__} must implement fetch_details or override crawl_jobs"
        )
        yield  # pragma: no cover  (makes this an async generator)

    def parse_details(
        self, ad: DiscoveredAd, item: Any, crawler_run_id: int
    ) -> RawJobInput:
        """Turns an item fetch_details yielded into a job. external_id need not
        be set: crawl_jobs sets it from the ad. A ValidationError skips the job
        as malformed, as in _save_stream."""
        raise NotImplementedError(
            f"{type(self).__name__} must implement parse_details or override crawl_jobs"
        )

    def session(self) -> AsyncContextManager:
        """Optional: something both discover and fetch_details use, such as one
        browser, opened before discover and closed after fetch_details (or when
        the crawl fails). The default does nothing."""
        return nullcontext()

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:
        """The incremental crawl: discover, check in, then open only the new ads.
        A crawler that opens every ad overrides this instead."""
        logger.info(f"{self.source_name}: crawl started.")

        async with self.session():
            new_ads = await self._discover_and_check_in(
                crawler_run_id, async_client, thunder_auth
            )
            logger.info(
                f"{self.source_name}: {self._ads_listed} ads listed, "
                f"{self._ads_known} already stored, {len(new_ads)} to open."
            )

            def parse(item: Tuple[DiscoveredAd, Any]) -> RawJobInput:
                ad, fetched = item
                job = self.parse_details(ad, fetched, crawler_run_id)
                return job.model_copy(update={"external_id": ad.external_id})

            usable_jobs = 0
            if new_ads:
                async with aclosing(
                    self.fetch_details(new_ads, crawler_run_id)
                ) as fetched:
                    usable_jobs = await self._save_stream(
                        fetched, parse, async_client, thunder_auth
                    )

        result = self._finish_crawl(usable_jobs, ads_listed=self._ads_listed)
        logger.info(f"{self.source_name}: crawl concluded.")
        return result

    # Reads the listing pages through discover, drops repeated and invalid ids,
    # and checks the ads in with the backend in chunks while discovery is still
    # running. Returns the ads to open, in the order they were found: the ones
    # the backend does not have, or every ad when FORCE_FULL_CRAWL is set.
    async def _discover_and_check_in(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> List[DiscoveredAd]:
        seen_ids = set()
        pending: List[DiscoveredAd] = []
        new_ads: List[DiscoveredAd] = []

        async with aclosing(self.discover()) as ads:
            async for ad in ads:
                external_id = (
                    ad.external_id.strip() if isinstance(ad.external_id, str) else ""
                )

                if not external_id or len(external_id) > MAX_EXTERNAL_ID_LENGTH:
                    logger.error(
                        f"{self.source_name}: Skipping an ad with an invalid "
                        f"external id {ad.external_id!r}"
                    )
                    self._count_jobs(failed=1)
                    continue

                if external_id in seen_ids:
                    continue
                seen_ids.add(external_id)
                self._ads_listed += 1
                if external_id != ad.external_id:
                    ad = DiscoveredAd(external_id=external_id, data=ad.data)

                if FORCE_FULL_CRAWL:
                    new_ads.append(ad)
                    continue
                pending.append(ad)
                if len(pending) >= CHECKIN_CHUNK_SIZE:
                    await self._check_in(
                        pending, new_ads, crawler_run_id, async_client, thunder_auth
                    )

        if pending:
            await self._check_in(
                pending, new_ads, crawler_run_id, async_client, thunder_auth
            )
        return new_ads

    # Checks one chunk of ads in with the backend: it stamps the ads it already
    # has with this run and answers with the ones it does not have, which are
    # added to new_ads. The chunk is cleared either way.
    #
    # If the check-in fails, the crawl is marked incomplete (so this source is
    # not reconciled and none of these ads' jobs can be closed) and the chunk's
    # ads are not opened: they are picked up again on the next run.
    async def _check_in(
        self,
        chunk: List[DiscoveredAd],
        new_ads: List[DiscoveredAd],
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> None:
        by_id = {ad.external_id: ad for ad in chunk}
        chunk.clear()

        unknown_ids = await self._post_check_in(
            list(by_id), crawler_run_id, async_client, thunder_auth
        )
        if unknown_ids is None:
            self._mark_page_failure(
                f"{self.source_name}: check-in failed for {len(by_id)} ads"
            )
            return

        unknown = set()
        for external_id in unknown_ids:
            ad = by_id.get(external_id)
            if ad is None:
                logger.warning(
                    f"{self.source_name}: Check-in answered with an id that was "
                    f"not sent: {external_id!r}"
                )
                continue
            unknown.add(external_id)
        # Keep the order the ads were found in
        new_ads.extend(
            ad for external_id, ad in by_id.items() if external_id in unknown
        )
        self._ads_known += len(by_id) - len(unknown)

    # Posts one check-in and returns the ids the backend does not have, or None
    # if it failed. It is retried like a batch-save: up to MAX_RETRIES attempts on
    # a retryable status, a timeout, a network error, a ThunderID token error or
    # an unreadable answer. Any other error status (400 for a bad request, 422
    # for a finished run or a disabled source) would fail the same way again, so
    # it is not retried.
    async def _post_check_in(
        self,
        external_ids: List[str],
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> Optional[List[str]]:
        what = f"{self.source_name}: Check-in of {len(external_ids)} ads"
        for attempt in range(1, MAX_RETRIES + 1):
            try:
                response = await async_client.post(
                    f"{BACKEND_BASE_URL}/jobs/seen",
                    json={
                        "crawler_run_id": crawler_run_id,
                        "source": self.source_name,
                        "external_ids": external_ids,
                    },
                    auth=thunder_auth,
                )
                response.raise_for_status()
                body = response.json()
                unknown_ids = (
                    body.get("unknown_ids") if isinstance(body, dict) else None
                )
                if not isinstance(unknown_ids, list) or not all(
                    isinstance(i, str) for i in unknown_ids
                ):
                    raise ValueError(f"no list of unknown_ids in {body!r}")
                return unknown_ids
            except ThunderTokenError as e:
                logger.error(
                    f"{what} could not obtain a ThunderID token on attempt "
                    f"{attempt}/{MAX_RETRIES}: {e}"
                )
            except httpx.TimeoutException as e:
                logger.error(
                    f"{what} timed out on attempt {attempt}/{MAX_RETRIES}: {e}"
                )
            except httpx.RequestError as e:
                logger.error(
                    f"{what} hit a network error on attempt {attempt}/{MAX_RETRIES}: {e}"
                )
            except httpx.HTTPStatusError as e:
                status = e.response.status_code
                if status >= 500 or status in RETRYABLE_STATUS_CODES:
                    logger.error(
                        f"{what} got status {status} on attempt "
                        f"{attempt}/{MAX_RETRIES}: {e.response.text}"
                    )
                    continue
                logger.error(
                    f"{what} was rejected with status {status}, NOT retrying "
                    f"(the same request would fail again): {e.response.text}"
                )
                return None
            except ValueError as e:
                logger.error(
                    f"{what} got an unreadable answer on attempt "
                    f"{attempt}/{MAX_RETRIES}: {e}"
                )
        return None

    # Parses each item `jobs` yields with `parse` and saves the jobs to the
    # backend in batches of BATCH_SIZE, while the crawl is still running.
    # Returns the number of usable jobs, for _finish_crawl.
    #
    # The last, partial batch is sent in a finally, so jobs already fetched are
    # saved even when the stream or `parse` raises partway, or the crawl is
    # cancelled. Without it, up to BATCH_SIZE - 1 jobs were lost whenever a
    # crawl stopped with an exception. (A pod that is killed outright, e.g. on
    # an OOM kill, still loses them: no code runs then.)
    async def _save_stream(
        self,
        jobs: AsyncIterator[T],
        parse: Callable[[T], RawJobInput],
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> int:
        job_batch: List[RawJobInput] = []
        usable_jobs = 0

        try:
            async for item in jobs:
                try:
                    job_input = parse(item)
                except ValidationError as e:
                    logger.warning(f"{self.source_name}: Skipping malformed job: {e}")
                    continue

                usable_jobs += self._is_usable(job_input)
                job_batch.append(job_input)

                if len(job_batch) >= BATCH_SIZE:
                    logger.info(
                        f"{self.source_name}: Flushing full batch of "
                        f"{len(job_batch)} job records to backend."
                    )
                    await self._flush_batch(async_client, thunder_auth, job_batch)
        finally:
            if job_batch:
                logger.info(
                    f"{self.source_name}: Flushing remaining {len(job_batch)} "
                    f"job records to backend."
                )
                await self._flush_batch(async_client, thunder_auth, job_batch)

        return usable_jobs

    async def _flush_batch(
        self,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
        job_batch: List[RawJobInput],
    ) -> None:

        try:
            pending = list(job_batch)
            attempt = 0

            while pending and attempt < MAX_RETRIES:
                attempt += 1

                try:
                    response = await async_client.post(
                        f"{BACKEND_BASE_URL}/jobs/batch-save",
                        json=[job.model_dump() for job in pending],
                        auth=thunder_auth,
                    )
                    response.raise_for_status()
                    body = response.json()

                    failed_jobs = {
                        f["job_id"]: f
                        for f in body.get("failed_jobs", [])
                        if "job_id" in f
                    }

                    if not failed_jobs:
                        pending = []
                        break

                    next_pending = []
                    for job in pending:
                        failure = failed_jobs.get(job.job_id)
                        if failure is None:
                            continue

                        status_code = failure.get("status_code")
                        if status_code and status_code not in RETRYABLE_STATUS_CODES:
                            logger.error(
                                f"Dropping job {job.job_id} — non-retryable status "
                                f"{failure['status_code']}: {failure.get('error')}"
                            )
                            self._count_jobs(attempted=0, failed=1)
                            continue

                        next_pending.append(job)

                    pending = next_pending
                    if pending:
                        logger.info(
                            f"Retrying {len(pending)} job(s) after attempt {attempt}/{MAX_RETRIES}"
                        )

                except ThunderTokenError as e:
                    logger.error(
                        f"Batch POST could not obtain a ThunderID token on attempt "
                        f"{attempt}/{MAX_RETRIES} ({len(pending)} jobs pending): {e}"
                    )
                    continue
                except httpx.TimeoutException as e:
                    logger.error(
                        f"Batch POST timed out on attempt {attempt}/{MAX_RETRIES} "
                        f"({len(pending)} jobs pending): {e}"
                    )
                    continue
                except httpx.RequestError as e:
                    logger.error(
                        f"Batch POST network error on attempt {attempt}/{MAX_RETRIES} "
                        f"({len(pending)} jobs pending): {e}"
                    )
                    continue
                except httpx.HTTPStatusError as e:
                    status = e.response.status_code
                    if status >= 500 or status == 429:
                        logger.error(
                            f"Batch POST rejected by backend with server error {status} "
                            f"on attempt {attempt}/{MAX_RETRIES} ({len(pending)} jobs "
                            f"pending): {e.response.text}"
                        )
                        continue
                    logger.error(
                        f"Batch POST rejected by backend with client error {status} — "
                        f"dropping this batch of {len(pending)} jobs, NOT retrying "
                        f"(same payload would fail again): {e.response.text}"
                    )
                    self._count_jobs(attempted=0, failed=len(pending))
                    pending = []
                    break
                except ValueError as e:
                    logger.error(
                        f"Batch POST returned 200 but body wasn't valid JSON on "
                        f"attempt {attempt}/{MAX_RETRIES} ({len(pending)} jobs pending): {e}"
                    )
                    continue

            if pending:
                logger.error(
                    f"Giving up on {len(pending)} job(s) after {attempt} attempt(s): "
                    f"{[job.job_id for job in pending]}"
                )
                self._count_jobs(attempted=0, failed=len(pending))

        finally:
            job_batch.clear()
