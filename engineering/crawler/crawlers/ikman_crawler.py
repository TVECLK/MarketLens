import logging
import re
import math
import time
from contextlib import asynccontextmanager
from typing import Any, AsyncIterator, List, Optional, Tuple
from urllib.parse import urlsplit

from .base_crawler import BaseJobCrawler, DiscoveredAd
from .source_names import IKMAN
from models import RawJobInput
from parsers import IkmanParser
from config import CRAWL_CONCURRENCY, BROWSER_RECYCLE_AFTER

from crawl4ai import (
    AsyncWebCrawler,
    CacheMode,
    CrawlerRunConfig,
    BrowserConfig,
    MemoryAdaptiveDispatcher,
)

# crawl4ai's per-page result; renamed so it isn't confused with our CrawlResult
from crawl4ai import CrawlResult as CrawlResultPage

logger = logging.getLogger(__name__)

BASE_URL = "https://ikman.lk"
LISTING_URL = f"{BASE_URL}/en/ads/sri-lanka/jobs"
# An ad's link is /en/ad/<slug>; the slug is the ad's id on ikman
AD_PATH = "/en/ad/"
ADS_PER_PAGE = 25


def ad_slug(href: str) -> str:
    """The ad's slug from its link: the path after /en/ad/, without a query string,
    a fragment or slashes around it. "" if the link is not an ad link."""
    path = urlsplit(href).path
    start = path.find(AD_PATH)
    if start == -1:
        return ""
    return path[start + len(AD_PATH) :].strip("/")


class IkmanCrawler(BaseJobCrawler):
    """Incremental: discover reads the listing pages, and fetch_details opens only
    the ads the backend does not have yet. Both use one browser, opened by
    session."""

    SOURCE_NAME = IKMAN

    def __init__(self):
        super().__init__()
        self._parser = IkmanParser(self.SOURCE_NAME)
        self._crawler: Optional[AsyncWebCrawler] = None
        # Set at the start of each discover; see _listing_url
        self._run_ts: int = 0

    @asynccontextmanager
    async def _browser(self):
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
        async with AsyncWebCrawler(config=browser_config) as crawler:
            self._crawler = crawler
            try:
                yield
            finally:
                self._crawler = None

    def session(self):
        return self._browser()

    # t makes the URL new
    def _listing_url(self, page: int) -> str:
        return f"{LISTING_URL}?page={page}&t={self._run_ts}"

    # This function returns the last page number from the site
    async def _get_last_page_from_text(self) -> int:
        result = await self._crawler.arun(
            url=self._listing_url(1),
            config=CrawlerRunConfig(cache_mode=CacheMode.BYPASS),
        )
        html_content = result.html or ""
        match = re.search(r"of ([\d,]+) ads", html_content)
        if match:
            total_ads = int(match.group(1).replace(",", ""))
            last_page = math.ceil(total_ads / ADS_PER_PAGE)
            logger.info(
                f"Ikman: Total Ads: {total_ads}, Calculated Last Page: {last_page}"
            )
            return last_page
        self._mark_page_failure("Ikman: Could not find the total ad count text.")
        return 1

    async def discover(self) -> AsyncIterator[DiscoveredAd]:
        self._run_ts = int(time.time())
        max_pages = await self._get_last_page_from_text()

        for page in range(1, max_pages + 1):
            res = await self._crawler.arun(
                url=self._listing_url(page),
                config=CrawlerRunConfig(cache_mode=CacheMode.BYPASS),
            )
            if not res.success:
                self._mark_page_failure(f"Ikman: Failed to fetch listing page {page}")
                continue

            for link in res.links.get("internal", []):
                href = link["href"]
                if AD_PATH not in href:
                    continue
                url = f"{BASE_URL}{href}" if href.startswith("/") else href
                # Top ads repeat on every page; the base crawl_jobs drops repeats
                yield DiscoveredAd(external_id=ad_slug(href), data={"url": url})

    # Opens the ads' pages concurrently. Results stream back in completion order,
    # not in the order of `ads`, so each one is matched to its ad by URL.
    async def fetch_details(
        self, ads: List[DiscoveredAd], crawler_run_id: int
    ) -> AsyncIterator[Tuple[DiscoveredAd, CrawlResultPage]]:
        by_url = {ad.data["url"]: ad for ad in ads}
        total = len(by_url)
        logger.info(f"Ikman: Opening {total} new ads.")

        # max_session_permit is the real limit here.
        dispatcher = MemoryAdaptiveDispatcher(
            memory_threshold_percent=98.0,
            recovery_threshold_percent=97.0,
            critical_threshold_percent=99.0,
            max_session_permit=CRAWL_CONCURRENCY,
        )
        results = await self._crawler.arun_many(
            urls=list(by_url),
            config=CrawlerRunConfig(cache_mode="BYPASS", stream=True),
            dispatcher=dispatcher,
        )

        i = 0
        async for result in results:
            i += 1
            ad = by_url.get(result.url)
            if ad is None:
                logger.error(
                    f"Ikman: Fetched a page that was not asked for ({result.url})"
                )
                self._count_jobs(failed=1)
                continue
            if not result.success or not result.markdown:
                logger.error(
                    f"Ikman: Failed to fetch job {i}/{total} "
                    f"({result.url}): {result.error_message}"
                )
                self._count_jobs(failed=1)
                continue
            self._count_jobs()
            yield ad, result

    def parse_details(
        self, ad: DiscoveredAd, item: Any, crawler_run_id: int
    ) -> RawJobInput:
        job_input = self._parser.parse_rule_based_fields(
            markdown=item.markdown.raw_markdown,
            crawler_run_id=crawler_run_id,
        )
        logger.info(
            f"Ikman: Processing job {ad.external_id}: "
            f"{job_input.job_role} at {job_input.employer}"
        )
        return job_input
