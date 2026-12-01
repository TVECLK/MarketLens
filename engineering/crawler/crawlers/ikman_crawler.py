import httpx
import logging
import re
import math
from typing import List

from .base_crawler import BaseJobCrawler, CrawlResult
from .source_names import IKMAN
from parsers import IkmanParser
from utils import ThunderAuth
from pydantic import ValidationError
from models import RawJobInput
from config import BATCH_SIZE, BROWSER_RECYCLE_AFTER, CRAWL_CONCURRENCY

from crawl4ai import (
    AsyncWebCrawler,
    CrawlerRunConfig,
    BrowserConfig,
    MemoryAdaptiveDispatcher,
)

logger = logging.getLogger(__name__)


class IkmanCrawler(BaseJobCrawler):
    SOURCE_NAME = IKMAN

    def __init__(self):
        super().__init__()
        self._parser = IkmanParser(self.SOURCE_NAME)

    # This function returns the last page number from the site
    async def _get_last_page_from_text(self) -> int:

        async with AsyncWebCrawler() as crawler:
            result = await crawler.arun(url="https://ikman.lk/en/ads/sri-lanka/jobs")
            html_content = result.html
            match = re.search(r"of ([\d,]+) ads", html_content)
            if match:
                total_ads = int(match.group(1).replace(",", ""))
                ads_per_page = 25
                last_page = math.ceil(total_ads / ads_per_page)
                logger.info(
                    f"Ikman: Total Ads: {total_ads}, Calculated Last Page: {last_page}"
                )
                return last_page
            else:
                self._mark_page_failure(
                    "Ikman: Could not find the total ad count text."
                )
                return 1

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:

        logger.info("Ikman: Ikman crawl started.")

        max_pages = await self._get_last_page_from_text()

        job_batch: List[RawJobInput] = []
        usable_jobs = 0

        # Tuned for small containers
        browser_config = BrowserConfig(
            headless=True,
            light_mode=True,
            memory_saving_mode=True,
            avoid_ads=True,
            # A full crawl loads ~10k pages; without this the one browser
            # session keeps growing until the container is OOM-killed
            max_pages_before_recycle=BROWSER_RECYCLE_AFTER,
            extra_args=[
                "--disable-gpu",
                "--no-sandbox",
                "--disable-dev-shm-usage",
                "--blink-settings=imagesEnabled=false",
            ],
        )

        # max_session_permit is the real limit here.
        dispatcher = MemoryAdaptiveDispatcher(
            memory_threshold_percent=98.0,
            recovery_threshold_percent=97.0,
            critical_threshold_percent=99.0,
            max_session_permit=CRAWL_CONCURRENCY,
        )

        async with AsyncWebCrawler(config=browser_config) as crawler:
            all_detail_urls = []

            for page in range(1, max_pages + 1):
                url = f"https://ikman.lk/en/ads/sri-lanka/jobs?page={page}"
                res = await crawler.arun(
                    url=url, config=CrawlerRunConfig(cache_mode="BYPASS")
                )
                if res.success:
                    links = [
                        f"https://ikman.lk{link['href']}"
                        if link["href"].startswith("/")
                        else link["href"]
                        for link in res.links.get("internal", [])
                        if "/en/ad/" in link["href"]
                    ]
                    all_detail_urls.extend(links)
                else:
                    self._mark_page_failure(
                        f"Ikman: Failed to fetch listing page {page}"
                    )

            unique_urls = list(set(all_detail_urls))
            logger.info(
                f"Ikman: Processing structural extraction queue for {len(unique_urls)} links."
            )

            detail_config = CrawlerRunConfig(cache_mode="BYPASS", stream=True)
            results_generator = await crawler.arun_many(
                urls=unique_urls, config=detail_config, dispatcher=dispatcher
            )

            # Results stream back in completion order, not page order, so jobs
            # are numbered against the whole queue instead of per page
            i = 0
            async for result in results_generator:
                i += 1
                if not result.success or not result.markdown:
                    logger.error(
                        f"Ikman: Failed to fetch job {i}/{len(unique_urls)} "
                        f"({result.url}): {result.error_message}"
                    )
                    self._count_jobs(failed=1)
                    continue

                try:
                    job_input = self._parser.parse_rule_based_fields(
                        markdown=result.markdown.raw_markdown,
                        crawler_run_id=crawler_run_id,
                    )
                except ValidationError as e:
                    logger.warning(
                        f"Ikman: Skipping malformed job at {result.url}: {e}"
                    )
                    continue

                logger.info(
                    f"Ikman: Processing job {i}/{len(unique_urls)} ({result.url}): "
                    f"{job_input.job_role} at {job_input.employer}"
                )
                self._count_jobs()
                usable_jobs += self._is_usable(job_input)
                job_batch.append(job_input)

                if len(job_batch) >= BATCH_SIZE:
                    await self._flush_batch(async_client, thunder_auth, job_batch)

            if job_batch:
                await self._flush_batch(async_client, thunder_auth, job_batch)

        result = self._finish_crawl(usable_jobs)
        logger.info("Ikman: Ikman crawl pass concluded.")
        return result
