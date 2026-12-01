import asyncio
import io
import logging
import re
import pytesseract
import httpx

from contextlib import aclosing
from typing import AsyncIterator, List
from bs4 import BeautifulSoup
from PIL import Image
from playwright.async_api import Browser, async_playwright
from pydantic import ValidationError
from .base_crawler import BaseJobCrawler, CrawlResult
from .source_names import TOPJOBS
from utils import ThunderAuth
from parsers import TopJobsParser
from models import RawJobInput
from config import BATCH_SIZE


# pytesseract path setup in docker container
pytesseract.pytesseract.tesseract_cmd = "/usr/bin/tesseract"

# Configuration variable setup
LISTING_URL = "https://www.topjobs.lk/applicant/vacancybyfunctionalarea.jsp?FA=&jst=OPEN&sQut=&txtKeyWord=&chkGovt=&chkParttime=&chkWalkin=&chkNGO="
TESSERACT_LANG = "eng+sin+tam"
POPUP_WAIT_TIMEOUT = 15000
USER_AGENT = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
# Memory-saving Chromium flags for small containers. Playwright already passes
# --disable-dev-shm-usage, --no-sandbox and turns off extensions and background
# work, so these add only what it doesn't. Images stay on: each ad is an image
# that gets screenshotted for OCR.
BROWSER_ARGS = [
    "--disable-gpu",
    "--aggressive-cache-discard",
    "--js-flags=--max-old-space-size=512",
]

logger = logging.getLogger(__name__)


class TopJobsCrawler(BaseJobCrawler):
    SOURCE_NAME = TOPJOBS

    def __init__(self):
        super().__init__()
        self._parser = TopJobsParser(self.SOURCE_NAME)

    async def _get_total_pages(self, html: str) -> int:
        soup = BeautifulSoup(html, "html.parser")
        pagination_div = soup.find("div", class_="pagin-block page-show")

        if pagination_div:
            text = pagination_div.get_text(strip=True)
            match = re.search(r"(\d+)\s*page\(s\)", text)
            if match:
                return int(match.group(1))

        self._mark_page_failure("TopJobs: Could not find the pagination text.")
        return 1

    async def _parse_listing_html(self, html: str) -> list[dict]:
        soup = BeautifulSoup(html, "html.parser")
        jobs = []
        rows = soup.find_all("tr", attrs={"onclick": re.compile(r"createAlert")})

        for row in rows:
            row_id = row.get("id")
            tds = row.find_all("td", recursive=False)
            if len(tds) < 6:
                continue

            jobs.append(
                {
                    "row_id": row_id,
                    "title": tds[2].find("h2").text.strip()
                    if tds[2].find("h2")
                    else "",
                    "employer": tds[2].find("h1").text.strip()
                    if tds[2].find("h1")
                    else "",
                    "location": tds[6].text.strip()
                    if len(tds) > 6
                    else (tds[5].text.strip() if len(tds) > 5 else ""),
                    "ocr_text": None,
                    "error": None,
                }
            )
        return jobs

    # Yields each job as soon as its OCR finishes, so the caller can send
    # batches to the backend while scraping continues instead of at the end.
    async def _iter_jobs(self) -> AsyncIterator[dict]:
        async with async_playwright() as p:
            browser = await p.chromium.launch(headless=True, args=BROWSER_ARGS)
            try:
                async for job in self._iter_jobs_in_browser(browser):
                    yield job
            finally:
                await browser.close()

    async def _iter_jobs_in_browser(self, browser: Browser) -> AsyncIterator[dict]:
        context = await browser.new_context(user_agent=USER_AGENT)
        page = await context.new_page()

        try:
            await page.goto(f"{LISTING_URL}&pageNo=1", wait_until="networkidle")
            total_pages = await self._get_total_pages(await page.content())
        except Exception as e:
            self._mark_page_failure(
                f"TopJobs: Failed to load the first listing page: {e}"
            )
            return

        logger.info(f"TopJobs: Total pages detected: {total_pages}")

        for page_num in range(1, total_pages + 1):
            logger.info(f"TopJobs: Scraping page {page_num} of {total_pages}...")
            try:
                if page_num > 1:
                    await page.goto(
                        f"{LISTING_URL}&pageNo={page_num}",
                        wait_until="networkidle",
                    )
                content = await page.content()
            except Exception as e:
                self._mark_page_failure(
                    f"TopJobs: Failed to load listing page {page_num}: {e}"
                )
                continue

            jobs = await self._parse_listing_html(content)
            if not jobs:
                self._mark_page_failure(
                    f"TopJobs: No jobs found on listing page {page_num}"
                )
                continue
            logger.info(
                f"TopJobs: Found {len(jobs)} jobs. Starting popup processing..."
            )

            for i, job in enumerate(jobs, start=1):
                logger.info(
                    f"TopJobs: Processing job {i}/{len(jobs)} on page {page_num} "
                    f"({job['row_id']}): {job['title']} at {job['employer']}"
                )
                popup = None
                try:
                    await asyncio.sleep(3)

                    async with context.expect_page(
                        timeout=POPUP_WAIT_TIMEOUT
                    ) as popup_info:
                        await page.evaluate(
                            f"document.getElementById('{job['row_id']}').click()"
                        )

                    popup = await popup_info.value
                    await popup.wait_for_load_state("networkidle")

                    all_images = popup.locator("img")
                    img_locator = None

                    for count in range(await all_images.count()):
                        candidate = all_images.nth(count)
                        box = await candidate.bounding_box()
                        if box and box["width"] > 500:
                            img_locator = candidate
                            break

                    if not img_locator:
                        logger.error(
                            "TopJobs: Could not find a large advertisement image."
                        )
                        self._count_jobs(failed=1)
                        continue

                    await img_locator.wait_for(
                        state="visible", timeout=POPUP_WAIT_TIMEOUT
                    )
                    screenshot_bytes = await img_locator.screenshot()
                    # Close before OCR so the tab isn't held during Tesseract
                    await popup.close()
                    popup = None

                    # OCR Processing
                    image = Image.open(io.BytesIO(screenshot_bytes)).convert("L")
                    if image.width < 1400:
                        scale = 1400 / image.width
                        image = image.resize(
                            (int(image.width * scale), int(image.height * scale))
                        )

                    image = image.point(lambda x: 0 if x < 180 else 255, "1")
                    job["ocr_text"] = " ".join(
                        pytesseract.image_to_string(image, lang=TESSERACT_LANG).split()
                    )

                    self._count_jobs()

                except Exception as e:
                    logger.error(f"TopJobs: Failed to process {job['row_id']}: {e}")
                    self._count_jobs(failed=1)
                    job["error"] = str(e)
                else:
                    # Outside the try so a failure while the caller handles the
                    # job isn't logged and counted as a scraping failure
                    yield job
                finally:
                    # A popup left open by a failed step would stay alive
                    # for the rest of the run, one more tab per failed job
                    if popup is not None:
                        try:
                            await popup.close()
                        except Exception as e:
                            logger.warning(
                                f"TopJobs: Could not close popup for {job['row_id']}: {e}"
                            )

    async def crawl_jobs(
        self,
        crawler_run_id: int,
        async_client: httpx.AsyncClient,
        thunder_auth: ThunderAuth,
    ) -> CrawlResult:

        logger.info("TopJobs: Top jobs crawl started.")

        job_batch: List[RawJobInput] = []
        usable_jobs = 0

        # aclosing makes sure the browser is closed even if this loop raises
        async with aclosing(self._iter_jobs()) as jobs:
            async for result in jobs:
                try:
                    job_input = self._parser.parse_rule_based_fields(
                        result, crawler_run_id
                    )
                except ValidationError as e:
                    logger.warning(f"TopJobs: Skipping malformed job: {e}")
                    continue

                usable_jobs += self._is_usable(job_input)
                job_batch.append(job_input)

                if len(job_batch) >= BATCH_SIZE:
                    logger.info(
                        f"TopJobs: Flushing full batch of {len(job_batch)} job records to backend."
                    )
                    await self._flush_batch(async_client, thunder_auth, job_batch)

        if job_batch:
            logger.info(
                f"TopJobs: Flushing remaining {len(job_batch)} job records to backend."
            )
            await self._flush_batch(async_client, thunder_auth, job_batch)

        result = self._finish_crawl(usable_jobs)
        logger.info("TopJobs: Top jobs crawl pass concluded.")
        return result
