import logging
import pytesseract
import httpx

from io import BytesIO
from contextlib import aclosing
from typing import AsyncIterator
from crawl4ai import AsyncWebCrawler, BrowserConfig
from bs4 import BeautifulSoup
from PIL import Image
from .base_crawler import BaseJobCrawler, CrawlResult
from .source_names import GOVERNMENTJOBS
from utils import ThunderAuth
from parsers import GovernmentJobsParser
from config import BROWSER_RECYCLE_AFTER

# pytesseract path setup in docker container
pytesseract.pytesseract.tesseract_cmd = "/usr/bin/tesseract"

# Configuration variable setup
TESSERACT_LANG = "eng+sin+tam"
IMAGE_URL = "amazonaws.com/mytutor.lk/vacancy"

logger = logging.getLogger(__name__)


class GovernmentJobsCrawler(BaseJobCrawler):
    SOURCE_NAME = GOVERNMENTJOBS

    def __init__(self):
        super().__init__()
        self._parser = GovernmentJobsParser(self.SOURCE_NAME)

    def _remove_sinhala_control_chars(self, text):
        cleaned_text = text.replace("\u200c", "").replace("\u200d", "")
        return cleaned_text

    # Raises on any failure (download, image decoding or OCR) so the caller counts
    # the job as failed instead of saving error text as its description
    async def _perform_ocr(self, async_client: httpx.AsyncClient, image_url):
        response = await async_client.get(image_url, timeout=10)
        response.raise_for_status()
        img = Image.open(BytesIO(response.content)).convert(
            "L"
        )  # Convert to grayscale for better OCR
        return " ".join(pytesseract.image_to_string(img, lang=TESSERACT_LANG).split())

    # Yields each job as soon as its OCR finishes, so the caller can send
    # batches to the backend while scraping continues instead of at the end.
    async def _iter_jobs(self, async_client: httpx.AsyncClient) -> AsyncIterator[dict]:
        base_url = "https://governmentjobs.lk/index.php?page={}&ipp=25&"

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

        # Open the crawler once for the whole process
        async with AsyncWebCrawler(config=browser_config) as crawler:
            result = await crawler.arun(
                url="https://governmentjobs.lk/index.php?page=1&ipp=25&"
            )
            if not result.success:
                self._mark_page_failure(
                    f"GovernmentJobs: Failed to fetch the first listing page: "
                    f"{result.error_message}"
                )
                return
            soup = BeautifulSoup(result.html, "html.parser")

            pagination = soup.select_one(".category-results .paginate")
            if pagination is None:
                self._mark_page_failure(
                    "GovernmentJobs: Could not find the pagination element."
                )
                return
            # The last word of the pagination is the page count; anything else
            # means the layout changed
            try:
                total_pages = int(pagination.text.split()[-1])
            except (ValueError, IndexError):
                self._mark_page_failure(
                    f"GovernmentJobs: Could not read the page count from the "
                    f"pagination text {pagination.text.strip()!r}"
                )
                return

            for page_num in range(1, total_pages + 1):
                current_url = base_url.format(page_num)

                # Fetch the specific page. arun normally reports a failure in
                # its result, but a crashed browser makes it raise instead.
                try:
                    page_result = await crawler.arun(url=current_url)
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

                # Iterate through each job
                for i, job_div in enumerate(job_divs, start=1):
                    try:
                        title = job_div.select_one("h5 strong").text.strip()
                        employer = job_div.select_one('a[href*="vtag"]').text.strip()
                        logger.info(
                            f"GovernmentJobs: Processing job {i}/{len(job_divs)} on "
                            f"page {page_num}: {title} at {employer}"
                        )

                        # Get the link to the detailed image page
                        image_page_link = job_div.select_one(
                            'a[href*="image-view.php"]'
                        )["href"]
                        full_image_page_url = (
                            "https://governmentjobs.lk/" + image_page_link
                        )

                        # Visit the detail page using the same crawler session
                        # MUST use await and arun()
                        img_res = await crawler.arun(url=full_image_page_url)
                        img_soup = BeautifulSoup(img_res.html, "html.parser")

                        img_tags = img_soup.select(".page-content img")

                        description = ""
                        for img_tag in img_tags:
                            src = img_tag.get("src")
                            if src and IMAGE_URL in src:
                                description = description + await self._perform_ocr(
                                    async_client, src
                                )

                        description = self._remove_sinhala_control_chars(description)

                        job = {
                            "title": title,
                            "employer": employer,
                            "location": "Sri Lanka",
                            "description": description.strip(),
                        }
                        self._count_jobs()

                    except Exception as e:
                        logger.error(
                            f"GovernmentJobs: Error parsing job {i}/{len(job_divs)} "
                            f"on page {page_num}: {e}"
                        )
                        self._count_jobs(failed=1)
                        continue

                    # Outside the try so a failure while the caller handles the
                    # job isn't logged and counted as a scraping failure
                    yield job

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:

        logger.info("GovernmentJobs: Government jobs crawl started.")

        # aclosing makes sure the browser is closed even if saving raises
        async with aclosing(self._iter_jobs(async_client)) as jobs:
            usable_jobs = await self._save_stream(
                jobs,
                lambda job: self._parser.parse_rule_based_fields(job, crawler_run_id),
                async_client,
                thunder_auth,
            )

        result = self._finish_crawl(usable_jobs)
        logger.info("GovernmentJobs: Government jobs crawl pass concluded.")
        return result
