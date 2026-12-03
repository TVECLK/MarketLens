import asyncio
import httpx
import logging
import math
from contextlib import aclosing
from typing import AsyncIterator
from utils import ThunderAuth

from .base_crawler import BaseJobCrawler, CrawlResult
from .source_names import ROOSTER
from parsers import RoosterParser

logger = logging.getLogger(__name__)


class RoosterCrawler(BaseJobCrawler):
    SOURCE_NAME = ROOSTER

    def __init__(self):
        super().__init__()
        self._parser = RoosterParser(self.SOURCE_NAME)

    # Yields each job as soon as its page is fetched, so the caller can send
    # batches to the backend while crawling continues instead of at the end.
    async def _iter_jobs(self, async_client: httpx.AsyncClient) -> AsyncIterator[dict]:
        base_url = "https://api.rooster.jobs/jobSearch/jobs/search"
        limit = 20

        # Initial call to get total count
        payload = {
            "query": [],
            "limit": limit,
            "page": 1,
            "filters": {"country": "Sri Lanka"},
        }

        try:
            response = await async_client.post(base_url, json=payload)
            response.raise_for_status()
            response_json = response.json()
        except httpx.RequestError as e:
            self._mark_page_failure(
                f"Rooster: Request failed while fetching initial job page: {e}"
            )
            return
        except httpx.HTTPStatusError as e:
            self._mark_page_failure(
                f"Rooster: Unexpected status {e.response.status_code} while fetching initial job page: {e}"
            )
            return
        except ValueError as e:
            self._mark_page_failure(
                f"Rooster: Failed to decode JSON from initial job page response: {e}"
            )
            return

        try:
            total_jobs = response_json["body"]["count"]
        except (KeyError, TypeError) as e:
            self._mark_page_failure(
                f"Rooster: Unexpected response structure, missing 'body.count': {e}"
            )
            return

        total_pages = math.ceil(total_jobs / limit)
        logger.info(
            f"Rooster: Total jobs to fetch: {total_jobs} over {total_pages} pages."
        )

        for page in range(1, total_pages + 1):
            payload["page"] = page

            try:
                response = await async_client.post(base_url, json=payload)
                response.raise_for_status()
                response_json = response.json()
            except httpx.RequestError as e:
                self._mark_page_failure(f"Rooster: Request failed on page {page}: {e}")
                continue
            except httpx.HTTPStatusError as e:
                self._mark_page_failure(
                    f"Rooster: Unexpected status {e.response.status_code} on page {page}: {e}"
                )
                continue
            except ValueError as e:
                self._mark_page_failure(
                    f"Rooster: Failed to decode JSON on page {page}: {e}"
                )
                continue

            try:
                page_jobs = response_json["body"]["data"]
            except (KeyError, TypeError) as e:
                self._mark_page_failure(
                    f"Rooster: Missing 'body.data' on page {page}, skipping: {e}"
                )
                continue
            # `"data": null` gets past the lookup above, but would raise a
            # TypeError in the loop below and end the whole crawl
            if not isinstance(page_jobs, list):
                self._mark_page_failure(
                    f"Rooster: 'body.data' on page {page} is "
                    f"{type(page_jobs).__name__}, not a list, skipping"
                )
                continue

            for i, job in enumerate(page_jobs, start=1):
                if not isinstance(job, dict):
                    logger.error(
                        f"Rooster: Job {i}/{len(page_jobs)} on page {page} is "
                        f"{type(job).__name__}, not an object, skipping it"
                    )
                    self._count_jobs(failed=1)
                    continue
                logger.info(
                    f"Rooster: Processing job {i}/{len(page_jobs)} on page {page}: "
                    f"{job.get('title')} at {job.get('company_name')}"
                )
                self._count_jobs()
                yield job

            await asyncio.sleep(1)

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:

        logger.info("Rooster: Rooster crawl started.")

        async with aclosing(self._iter_jobs(async_client)) as jobs:
            usable_jobs = await self._save_stream(
                jobs,
                lambda job: self._parser.parse_rule_based_fields(job, crawler_run_id),
                async_client,
                thunder_auth,
            )

        result = self._finish_crawl(usable_jobs)
        logger.info("Rooster: Rooster crawl pass concluded.")
        return result
