import asyncio
import httpx
import logging
import math
from contextlib import aclosing
from typing import AsyncIterator, List
from pydantic import ValidationError
from utils import ThunderAuth
from config import BATCH_SIZE

from .base_crawler import BaseJobCrawler, CrawlResult
from .source_names import ROOSTER
from parsers import RoosterParser
from models import RawJobInput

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

            for i, job in enumerate(page_jobs, start=1):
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

        job_batch: List[RawJobInput] = []
        usable_jobs = 0

        async with aclosing(self._iter_jobs(async_client)) as jobs:
            async for result in jobs:
                try:
                    job_input = self._parser.parse_rule_based_fields(
                        result, crawler_run_id
                    )
                except ValidationError as e:
                    logger.warning(f"Rooster: Skipping malformed job: {e}")
                    continue

                usable_jobs += self._is_usable(job_input)
                job_batch.append(job_input)

                if len(job_batch) >= BATCH_SIZE:
                    logger.info(
                        f"Rooster: Flushing full batch of {len(job_batch)} job records to backend."
                    )
                    await self._flush_batch(async_client, thunder_auth, job_batch)

        if job_batch:
            logger.info(
                f"Rooster: Flushing remaining {len(job_batch)} job records to backend."
            )
            await self._flush_batch(async_client, thunder_auth, job_batch)

        result = self._finish_crawl(usable_jobs)
        logger.info("Rooster: Rooster crawl pass concluded.")
        return result
