import asyncio
import httpx
import logging
import random

from typing import AsyncIterator, List, Optional, Tuple
from bs4 import BeautifulSoup
from .base_crawler import BaseJobCrawler, CrawlResult, DiscoveredAd
from .source_names import XPRESSJOBS
from models import RawJobInput
from utils import ThunderAuth
from parsers import XpressJobsParser

logger = logging.getLogger(__name__)

LIST_URL = (
    "https://xpress.jobs/api/jobs/searchJobs?page={}&pageSize=20&keyword=&locations="
    "&sectors=&jobTypes=&careerLevels=&sortBy=SortedCreateDate+DESC&byCVLess=false"
    "&byWalkIn=false"
)
DETAILS_URL = "https://xpress.jobs/api/jobs/publishedJob?jobId={}"
# Seconds to wait after each listing page and each job's details, to go easy
# on the site: a random time in this range, so the requests don't come at a
# fixed rhythm
MIN_DELAY_SECONDS = 1
MAX_DELAY_SECONDS = 10


async def _pause() -> None:
    await asyncio.sleep(random.uniform(MIN_DELAY_SECONDS, MAX_DELAY_SECONDS))


class XpressJobsCrawler(BaseJobCrawler):
    """Incremental: discover pages through the search API, and fetch_details
    calls the details API only for the jobs the backend does not have yet."""

    SOURCE_NAME = XPRESSJOBS

    def __init__(self):
        super().__init__()
        self._parser = XpressJobsParser(self.SOURCE_NAME)
        # Set by crawl_jobs: discover and fetch_details call the site with it
        self._client: Optional[httpx.AsyncClient] = None

    def _clean_html(self, html_content):
        if not html_content:
            return ""
        soup = BeautifulSoup(html_content, "html.parser")
        return soup.get_text(separator=" ").strip()

    async def _fetch_job_details(self, job_id):
        url = DETAILS_URL.format(job_id)

        try:
            response = await self._client.get(url)
            response.raise_for_status()

            if response.status_code != 200:
                logger.warning(
                    f"Unexpected status {response.status_code} while fetching job {job_id}"
                )
                return None

            data = response.json()

            job_item = data.get("jobItem") or {}
            return {
                "job_title": data.get("jobTitle"),
                "employer": job_item.get("organizationName"),
                "location": job_item.get("locations"),
                "description": self._clean_html(data.get("jobInfo", "")),
            }

        except httpx.HTTPStatusError as e:
            logger.warning(
                f"Unexpected status {e.response.status_code} while fetching job {job_id}"
            )
            return None
        except httpx.RequestError as e:
            logger.warning(f"Request failed while fetching job {job_id}: {e}")
            return None
        except ValueError as e:
            logger.warning(f"Failed to decode JSON for job {job_id}: {e}")
            return None
        except AttributeError as e:
            logger.warning(f"Unexpected response structure for job {job_id}: {e}")
            return None

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:
        # The site is called with the same client as the backend, as before
        self._client = async_client
        try:
            return await super().crawl_jobs(crawler_run_id, async_client, thunder_auth)
        finally:
            self._client = None

    # Pages through the search results until an empty page. A page that fails
    # ends the paging, since the pages after it can't be told apart from the end
    async def discover(self) -> AsyncIterator[DiscoveredAd]:
        page = 1

        while True:
            logger.info(f"XpressJobs: --- Fetching page {page} ---")

            try:
                response = await self._client.get(LIST_URL.format(page), timeout=10)
                # An error status (e.g. a 429 or 503 with an empty JSON body) must
                # not be mistaken for the last page
                response.raise_for_status()
                jobs_list = response.json()
                if not isinstance(jobs_list, list):
                    raise ValueError(f"expected a list, got {type(jobs_list).__name__}")
            except Exception as e:
                self._mark_page_failure(f"XpressJobs: Error fetching page {page}: {e}")
                break

            if not jobs_list:
                logger.info("XpressJobs: No more jobs found. Finishing.")
                break

            for i, job_summary in enumerate(jobs_list, start=1):
                # One malformed entry is one failed job; it must not end the
                # whole crawl with a KeyError
                job_id = (
                    job_summary.get("jobId") if isinstance(job_summary, dict) else None
                )
                if not job_id:
                    logger.error(
                        f"XpressJobs: Job {i}/{len(jobs_list)} on page {page} "
                        f"has no jobId, skipping it"
                    )
                    self._count_jobs(failed=1)
                    continue

                yield DiscoveredAd(
                    external_id=str(job_id),
                    data={"job_id": job_id, "title": job_summary.get("jobTitle")},
                )

            page += 1
            await _pause()

    # Calls the details API for each new job, one at a time as before
    async def fetch_details(
        self, ads: List[DiscoveredAd], crawler_run_id: int
    ) -> AsyncIterator[Tuple[DiscoveredAd, dict]]:
        total = len(ads)
        logger.info(f"XpressJobs: Fetching the details of {total} new jobs.")

        for i, ad in enumerate(ads, start=1):
            logger.info(
                f"XpressJobs: Processing job {i}/{total} "
                f"({ad.external_id}): {ad.data['title']}"
            )
            details = await self._fetch_job_details(ad.data["job_id"])
            if details:
                self._count_jobs()
                yield ad, details
            else:
                self._count_jobs(failed=1)

            await _pause()

    def parse_details(
        self, ad: DiscoveredAd, item: dict, crawler_run_id: int
    ) -> RawJobInput:
        return self._parser.parse_rule_based_fields(item, crawler_run_id)
