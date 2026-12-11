import logging
import pytesseract
import httpx

from io import BytesIO
from contextlib import asynccontextmanager
from typing import AsyncIterator, List, Optional, Tuple
from urllib.parse import parse_qs, urlsplit
from crawl4ai import AsyncWebCrawler, BrowserConfig
from bs4 import BeautifulSoup
from PIL import Image
from .base_crawler import BaseJobCrawler, DiscoveredAd
from .source_names import GOVERNMENTJOBS
from models import RawJobInput
from parsers import GovernmentJobsParser
from config import BROWSER_RECYCLE_AFTER

# pytesseract path setup in docker container
pytesseract.pytesseract.tesseract_cmd = "/usr/bin/tesseract"

# Configuration variable setup
TESSERACT_LANG = "eng+sin+tam"
IMAGE_URL = "amazonaws.com/mytutor.lk/vacancy"

BASE_URL = "https://governmentjobs.lk/"
LISTING_URL = BASE_URL + "index.php?page={}&ipp=25&"
IMAGE_TIMEOUT_SECONDS = 10

logger = logging.getLogger(__name__)


def vacancy_id(href: str) -> str:
    """The vacancy's id from its image page link (image-view.php?vid=<id>&type=en).
    A vacancy's Sinhala and English images share it. "" if the link has none."""
    values = parse_qs(urlsplit(href).query).get("vid", [])
    return values[0].strip() if values else ""


class GovernmentJobsCrawler(BaseJobCrawler):
    """Incremental: discover reads the listing pages, which already hold each
    vacancy's title and employer, and fetch_details opens the image page and runs
    OCR only for the vacancies the backend does not have yet. Both use one
    browser, opened by session."""

    SOURCE_NAME = GOVERNMENTJOBS

    def __init__(self):
        super().__init__()
        self._parser = GovernmentJobsParser(self.SOURCE_NAME)
        self._crawler: Optional[AsyncWebCrawler] = None
        # Downloads the vacancy images for OCR
        self._images: Optional[httpx.AsyncClient] = None

    @asynccontextmanager
    async def _session(self):
        # Tuned for small containers
        browser_config = BrowserConfig(
            headless=True,
            light_mode=True,
            memory_saving_mode=True,
            avoid_ads=True,
            # Every listing page and every job's image page loads in this one
            # session; without this it keeps growing over a long crawl
            max_pages_before_recycle=BROWSER_RECYCLE_AFTER,
            extra_args=[
                "--disable-gpu",
                "--no-sandbox",
                "--disable-dev-shm-usage",
                "--blink-settings=imagesEnabled=false",
            ],
        )
        async with (
            AsyncWebCrawler(config=browser_config) as crawler,
            httpx.AsyncClient(timeout=IMAGE_TIMEOUT_SECONDS) as images,
        ):
            self._crawler = crawler
            self._images = images
            try:
                yield
            finally:
                self._crawler = None
                self._images = None

    def session(self):
        return self._session()

    def _remove_sinhala_control_chars(self, text):
        cleaned_text = text.replace("‌", "").replace("‍", "")
        return cleaned_text

    # Raises on any failure (download, image decoding or OCR) so the caller counts
    # the job as failed instead of saving error text as its description
    async def _perform_ocr(self, image_url):
        response = await self._images.get(image_url)
        response.raise_for_status()
        img = Image.open(BytesIO(response.content)).convert(
            "L"
        )  # Convert to grayscale for better OCR
        return " ".join(pytesseract.image_to_string(img, lang=TESSERACT_LANG).split())

    # Reads the page count from the first listing page, or returns 0 after
    # marking the crawl incomplete
    async def _get_total_pages(self) -> int:
        result = await self._crawler.arun(url=LISTING_URL.format(1))
        if not result.success:
            self._mark_page_failure(
                f"GovernmentJobs: Failed to fetch the first listing page: "
                f"{result.error_message}"
            )
            return 0
        soup = BeautifulSoup(result.html, "html.parser")

        pagination = soup.select_one(".category-results .paginate")
        if pagination is None:
            self._mark_page_failure(
                "GovernmentJobs: Could not find the pagination element."
            )
            return 0
        # The last word of the pagination is the page count; anything else
        # means the layout changed
        try:
            return int(pagination.text.split()[-1])
        except (ValueError, IndexError):
            self._mark_page_failure(
                f"GovernmentJobs: Could not read the page count from the "
                f"pagination text {pagination.text.strip()!r}"
            )
            return 0

    async def discover(self) -> AsyncIterator[DiscoveredAd]:
        total_pages = await self._get_total_pages()

        for page_num in range(1, total_pages + 1):
            # arun normally reports a failure in its result, but a crashed
            # browser makes it raise instead
            try:
                page_result = await self._crawler.arun(url=LISTING_URL.format(page_num))
            except Exception as e:
                self._mark_page_failure(
                    f"GovernmentJobs: Failed to fetch listing page {page_num}: {e}"
                )
                continue
            if not page_result.success:
                self._mark_page_failure(
                    f"GovernmentJobs: Failed to fetch listing page {page_num}"
                )
                continue
            page_soup = BeautifulSoup(page_result.html, "html.parser")

            job_divs = page_soup.select(".grid-view.product")
            if not job_divs:
                self._mark_page_failure(
                    f"GovernmentJobs: No jobs found on listing page {page_num}"
                )
                continue

            for i, job_div in enumerate(job_divs, start=1):
                # A vacancy that can't be read is counted as failed, as one
                # that fails to open is
                try:
                    title = job_div.select_one("h5 strong").text.strip()
                    employer = job_div.select_one('a[href*="vtag"]').text.strip()
                    # The first image page; a vacancy with Sinhala and English
                    # images lists the Sinhala one first
                    image_page_link = job_div.select_one('a[href*="image-view.php"]')[
                        "href"
                    ]
                except (AttributeError, TypeError, KeyError) as e:
                    logger.error(
                        f"GovernmentJobs: Could not read job {i}/{len(job_divs)} "
                        f"on page {page_num}: {e}"
                    )
                    self._count_jobs(failed=1)
                    continue

                yield DiscoveredAd(
                    external_id=vacancy_id(image_page_link),
                    data={
                        "title": title,
                        "employer": employer,
                        "url": BASE_URL + image_page_link,
                    },
                )

    # Opens each new vacancy's image page and runs OCR on its images, one
    # vacancy at a time as before
    async def fetch_details(
        self, ads: List[DiscoveredAd], crawler_run_id: int
    ) -> AsyncIterator[Tuple[DiscoveredAd, dict]]:
        total = len(ads)
        logger.info(f"GovernmentJobs: Opening {total} new vacancies.")

        for i, ad in enumerate(ads, start=1):
            logger.info(
                f"GovernmentJobs: Processing job {i}/{total}: "
                f"{ad.data['title']} at {ad.data['employer']}"
            )
            try:
                img_res = await self._crawler.arun(url=ad.data["url"])
                if not img_res.success:
                    raise RuntimeError(
                        f"could not open {ad.data['url']}: {img_res.error_message}"
                    )
                img_soup = BeautifulSoup(img_res.html, "html.parser")

                description = ""
                for img_tag in img_soup.select(".page-content img"):
                    src = img_tag.get("src")
                    if src and IMAGE_URL in src:
                        description = description + await self._perform_ocr(src)

                description = self._remove_sinhala_control_chars(description)
            except Exception as e:
                logger.error(
                    f"GovernmentJobs: Error fetching job {i}/{total} "
                    f"({ad.external_id}): {e}"
                )
                self._count_jobs(failed=1)
                continue

            self._count_jobs()
            # Outside the try so a failure while the caller handles the job
            # isn't logged and counted as a scraping failure
            yield (
                ad,
                {
                    "title": ad.data["title"],
                    "employer": ad.data["employer"],
                    "location": "Sri Lanka",
                    "description": description.strip(),
                },
            )

    def parse_details(
        self, ad: DiscoveredAd, item: dict, crawler_run_id: int
    ) -> RawJobInput:
        return self._parser.parse_rule_based_fields(item, crawler_run_id)
