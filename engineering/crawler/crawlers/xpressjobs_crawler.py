import asyncio
import httpx
import logging

from contextlib import aclosing
from typing import AsyncIterator, List
from bs4 import BeautifulSoup
from pydantic import ValidationError
from .base_crawler import BaseJobCrawler, CrawlResult
from .source_names import XPRESSJOBS
from utils import ThunderAuth
from parsers import XpressJobsParser
from models import RawJobInput
from config import BATCH_SIZE

logger = logging.getLogger(__name__)


class XpressJobsCrawler(BaseJobCrawler):
    SOURCE_NAME = XPRESSJOBS

    def __init__(self):
        super().__init__()
        self._parser = XpressJobsParser(self.SOURCE_NAME)

    def _clean_html(self, html_content):
        if not html_content:
            return ""
        soup = BeautifulSoup(html_content, "html.parser")
        return soup.get_text(separator=" ").strip()

    async def _fetch_job_details(self, async_client: httpx.AsyncClient, job_id):
        url = f"https://xpress.jobs/api/jobs/publishedJob?jobId={job_id}"

        try:
            response = await async_client.get(url)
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

    # Yields each job as soon as its details are fetched, so the caller can send
    # batches to the backend while crawling continues instead of at the end.
    async def _iter_jobs(self, async_client: httpx.AsyncClient) -> AsyncIterator[dict]:
        page = 1

        while True:
            logger.info(f"XpressJobs: --- Fetching page {page} ---")

            # Build the URL with the current page
            list_url = f"https://xpress.jobs/api/jobs/searchJobs?page={page}&pageSize=20&keyword=&locations=&sectors=&jobTypes=&careerLevels=&sortBy=SortedCreateDate+DESC&byCVLess=false&byWalkIn=false"

            try:
                response = await async_client.get(list_url, timeout=10)
                # An error status (e.g. a 429 or 503 with an empty JSON body) must
                # not be mistaken for the last page
                response.raise_for_status()
                jobs_list = response.json()
                if not isinstance(jobs_list, list):
                    raise ValueError(f"expected a list, got {type(jobs_list).__name__}")
            except Exception as e:
                self._mark_page_failure(f"XpressJobs: Error fetching page {page}: {e}")
                break

            # Break the loop if the list is empty
            if not jobs_list:
                logger.info("XpressJobs: No more jobs found. Finishing.")
                break

            # Process each job on the current page
            for i, job_summary in enumerate(jobs_list, start=1):
                job_id = job_summary["jobId"]
                logger.info(
                    f"XpressJobs: Processing job {i}/{len(jobs_list)} on page {page} "
                    f"({job_id}): {job_summary['jobTitle']}"
                )

                details = await self._fetch_job_details(async_client, job_id)
                if details:
                    self._count_jobs()
                    yield details
                else:
                    self._count_jobs(failed=1)

                await asyncio.sleep(10)

            # Move to next page
            page += 1

            await asyncio.sleep(10)

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:

        logger.info("XpressJobs: Xpress jobs crawl started.")

        job_batch: List[RawJobInput] = []
        usable_jobs = 0

        async with aclosing(self._iter_jobs(async_client)) as jobs:
            async for result in jobs:
                try:
                    job_input = self._parser.parse_rule_based_fields(
                        result, crawler_run_id
                    )
                except ValidationError as e:
                    logger.warning(f"XpressJobs: Skipping malformed job: {e}")
                    continue

                usable_jobs += self._is_usable(job_input)
                job_batch.append(job_input)

                if len(job_batch) >= BATCH_SIZE:
                    logger.info(
                        f"XpressJobs: Flushing full batch of {len(job_batch)} job records to backend."
                    )
                    await self._flush_batch(async_client, thunder_auth, job_batch)

        if job_batch:
            logger.info(
                f"XpressJobs: Flushing remaining {len(job_batch)} job records to backend."
            )
            await self._flush_batch(async_client, thunder_auth, job_batch)

        result = self._finish_crawl(usable_jobs)
        logger.info("XpressJobs: Xpress jobs crawl pass concluded.")
        return result
