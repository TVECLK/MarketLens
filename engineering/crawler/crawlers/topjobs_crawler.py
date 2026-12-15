import asyncio
import io
import logging
import re
import pytesseract
import httpx

from contextlib import asynccontextmanager
from typing import AsyncIterator, List, Optional, Tuple
from urllib.parse import urlencode, urlsplit
from bs4 import BeautifulSoup
from PIL import Image
from playwright.async_api import Browser, BrowserContext, Page, async_playwright
from playwright.async_api import TimeoutError as PlaywrightTimeoutError
from .base_crawler import BaseJobCrawler, DiscoveredAd
from .source_names import TOPJOBS
from models import RawJobInput
from parsers import TopJobsParser
from config import BROWSER_RECYCLE_AFTER


# pytesseract path setup in docker container
pytesseract.pytesseract.tesseract_cmd = "/usr/bin/tesseract"

# Configuration variable setup
LISTING_URL = "https://www.topjobs.lk/applicant/vacancybyfunctionalarea.jsp?FA=&jst=OPEN&sQut=&txtKeyWord=&chkGovt=&chkParttime=&chkWalkin=&chkNGO="
# The page a listing row's createAlert(...) opens in a popup
AD_URL = "https://www.topjobs.lk/employer/JobAdvertismentServlet"
AD_URL_PG = "applicant/vacancybyfunctionalarea.jsp"
TESSERACT_LANG = "eng+sin+tam"
AD_LOAD_TIMEOUT = 30000
IMAGE_WAIT_TIMEOUT = 15000
# Seconds to wait before opening each ad, to go easy on the site
AD_DELAY_SECONDS = 3
# Start a fresh browser session after this many failed jobs in a row, so one
# stuck session can't fail every job until the next BROWSER_RECYCLE_AFTER
MAX_CONSECUTIVE_FAILURES = 5
# True once the ad poster has loaded and is drawn large on the page. The site
# banner is wide but only ~200px tall, and a still-loading image is drawn only
# a few px tall, so neither counts.
AD_IMAGE_LOADED_JS = """
() => Array.from(document.images).some(img => {
    const box = img.getBoundingClientRect();
    return img.complete && img.naturalWidth > 0 && box.width > 500 && box.height > 500;
})
"""
# Ad pages sometimes stall for a while and then load fine, so a job that
# times out is tried once more before it counts as failed
AD_LOAD_ATTEMPTS = 2
LISTING_FETCH_TIMEOUT = 60
LISTING_FETCH_ATTEMPTS = 3
LISTING_RETRY_DELAY_SECONDS = 5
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


def listing_url(page_num: int) -> str:
    return f"{LISTING_URL}&pageNo={page_num}"


class TopJobsCrawler(BaseJobCrawler):
    """Incremental: discover reads the listing pages over HTTP, and
    fetch_details opens the ad and runs OCR only for the jobs the backend does
    not have yet. The ad's id is its topjobs job number."""

    SOURCE_NAME = TOPJOBS

    def __init__(self):
        super().__init__()
        self._parser = TopJobsParser(self.SOURCE_NAME)
        # Set by session
        self._http: Optional[httpx.AsyncClient] = None
        self._browser: Optional[Browser] = None
        # The current browser session; fetch_details replaces it now and then
        self._context: Optional[BrowserContext] = None
        self._jobs_in_session = 0
        self._consecutive_failures = 0

    # ---------- Session ----------

    @asynccontextmanager
    async def _session(self):
        # A client of its own: the one passed to crawl_jobs is for the backend
        async with (
            httpx.AsyncClient(
                headers={"User-Agent": USER_AGENT},
                timeout=LISTING_FETCH_TIMEOUT,
                follow_redirects=True,
            ) as http,
            async_playwright() as p,
        ):
            browser = await p.chromium.launch(headless=True, args=BROWSER_ARGS)
            self._http = http
            self._browser = browser
            try:
                self._context = await self._new_context()
                yield
            finally:
                try:
                    if self._context is not None:
                        await self._context.close()
                finally:
                    await browser.close()
                    self._http = None
                    self._browser = None
                    self._context = None

    def session(self):
        return self._session()

    async def _new_context(self) -> BrowserContext:
        context = await self._browser.new_context(user_agent=USER_AGENT)
        await context.route("**/*", self._block_unneeded_requests)
        return context

    # Only topjobs' own pages, scripts, styles and ad images (/logo/...) are
    # needed. Trackers and other images sometimes hang for minutes, holding up
    # the page and one of Chromium's 6 connections to the site.
    @staticmethod
    async def _block_unneeded_requests(route):
        request = route.request
        host = urlsplit(request.url).hostname or ""
        if (
            not host.endswith("topjobs.lk")
            or request.resource_type in ("font", "media")
            or (request.resource_type == "image" and "/logo/" not in request.url)
        ):
            await route.abort()
        else:
            await route.continue_()

    # Over thousands of jobs a browser session keeps growing until the
    # container is OOM-killed. A fresh session every BROWSER_RECYCLE_AFTER jobs
    # frees what the old one held. A run of failures also gets a fresh session,
    # in case the session itself is what's broken.
    async def _recycle_session_if_due(self) -> None:
        if self._consecutive_failures >= MAX_CONSECUTIVE_FAILURES:
            reason = f"{self._consecutive_failures} failed jobs in a row"
        elif self._jobs_in_session >= BROWSER_RECYCLE_AFTER:
            reason = f"{self._jobs_in_session} jobs"
        else:
            return
        logger.info(f"TopJobs: Starting a fresh browser session after {reason}")
        old, self._context = self._context, None
        await old.close()
        self._context = await self._new_context()
        self._jobs_in_session = 0
        self._consecutive_failures = 0

    # ---------- Listing ----------

    def _get_total_pages(self, html: str) -> int:
        soup = BeautifulSoup(html, "html.parser")
        # "page-show" is added to this div by the page's JavaScript, so it isn't
        # in the HTML as served
        pagination_div = soup.find("div", class_="pagin-block")

        if pagination_div:
            text = pagination_div.get_text(strip=True)
            match = re.search(r"(\d+)\s*page\(s\)", text)
            if match:
                return int(match.group(1))

        self._mark_page_failure("TopJobs: Could not find the pagination text.")
        return 1

    # Returns the jobs on a listing page, read from its rows. A row whose
    # createAlert(...) can't be read is counted as a failed job.
    def _parse_listing_html(self, html: str, page_num: int) -> List[DiscoveredAd]:
        soup = BeautifulSoup(html, "html.parser")
        ads = []
        rows = soup.find_all("tr", attrs={"onclick": re.compile(r"createAlert")})

        for row in rows:
            tds = row.find_all("td", recursive=False)
            if len(tds) < 6:
                continue

            # createAlert('<row>','<agent code>','<job number>','<employer code>',...)
            # does window.open(<ad url>, 1098, ...). The 2nd argument is the
            # window *name*, so every row opens into the same window "1098":
            # once one popup is left open, later clicks reuse it and no new page
            # ever appears. So the ad URL is built here and opened directly.
            # The first argument is only the row's position on the page; the
            # job number is the ad's id.
            onclick_args = re.findall(r"'([^']*)'", row.get("onclick", ""))
            if len(onclick_args) < 4:
                logger.error(
                    f"TopJobs: Skipping a row on page {page_num}: unexpected "
                    f"onclick {row.get('onclick')!r}"
                )
                self._count_jobs(failed=1)
                continue
            rid, agent_code, job_number, employer_code = onclick_args[:4]
            ad_url = f"{AD_URL}?" + urlencode(
                {
                    "rid": rid,
                    "ac": agent_code,
                    "jc": job_number,
                    "ec": employer_code,
                    "pg": AD_URL_PG,
                }
            )

            h2 = tds[2].find("h2")
            h1 = tds[2].find("h1")
            ads.append(
                DiscoveredAd(
                    external_id=job_number,
                    data={
                        "ad_url": ad_url,
                        "listing_url": listing_url(page_num),
                        "title": h2.text.strip() if h2 else "",
                        "employer": h1.text.strip() if h1 else "",
                        "location": tds[6].text.strip()
                        if len(tds) > 6
                        else tds[5].text.strip(),
                    },
                )
            )
        return ads

    # The listing is plain HTML (about 2 MB, ~900 rows), so it's fetched without
    # the browser: over HTTP it takes a few seconds, while Chromium often
    # couldn't finish loading and laying it out within 30s on Choreo.
    async def _fetch_listing(self, page_num: int) -> str:
        url = listing_url(page_num)
        for attempt in range(1, LISTING_FETCH_ATTEMPTS + 1):
            try:
                response = await self._http.get(url)
                response.raise_for_status()
                return response.text
            except httpx.HTTPError as e:
                if attempt == LISTING_FETCH_ATTEMPTS:
                    raise
                logger.warning(
                    f"TopJobs: Fetching listing page {page_num} failed "
                    f"(attempt {attempt}/{LISTING_FETCH_ATTEMPTS}), retrying: {e!r}"
                )
                await asyncio.sleep(LISTING_RETRY_DELAY_SECONDS)

    async def discover(self) -> AsyncIterator[DiscoveredAd]:
        try:
            first_listing_html = await self._fetch_listing(1)
        except Exception as e:
            self._mark_page_failure(
                f"TopJobs: Failed to load the first listing page: {e}"
            )
            return
        total_pages = self._get_total_pages(first_listing_html)
        logger.info(f"TopJobs: Total pages detected: {total_pages}")

        for page_num in range(1, total_pages + 1):
            logger.info(f"TopJobs: Reading listing page {page_num} of {total_pages}")
            try:
                content = (
                    first_listing_html
                    if page_num == 1
                    else await self._fetch_listing(page_num)
                )
            except Exception as e:
                self._mark_page_failure(
                    f"TopJobs: Failed to load listing page {page_num}: {e}"
                )
                continue

            ads = self._parse_listing_html(content, page_num)
            if not ads:
                self._mark_page_failure(
                    f"TopJobs: No jobs found on listing page {page_num}"
                )
                continue
            logger.info(f"TopJobs: Found {len(ads)} jobs on page {page_num}.")
            for ad in ads:
                yield ad

    # ---------- Ads ----------

    async def _load_ad(self, ad_page: Page, ad: DiscoveredAd) -> None:
        # Waits only for the HTML and then the ad image itself: "load" and
        # "networkidle" also wait on every script, font and tracker on the page
        for attempt in range(1, AD_LOAD_ATTEMPTS + 1):
            try:
                await ad_page.goto(
                    ad.data["ad_url"],
                    wait_until="domcontentloaded",
                    referer=ad.data["listing_url"],
                    timeout=AD_LOAD_TIMEOUT,
                )
                await ad_page.wait_for_function(
                    AD_IMAGE_LOADED_JS, timeout=IMAGE_WAIT_TIMEOUT
                )
                return
            except PlaywrightTimeoutError as e:
                if attempt == AD_LOAD_ATTEMPTS:
                    raise
                logger.warning(
                    f"TopJobs: Ad for {ad.external_id} timed out "
                    f"(attempt {attempt}/{AD_LOAD_ATTEMPTS}), retrying: "
                    f"{str(e).splitlines()[0]}"
                )

    # Opens the ad in a tab of its own, screenshots the ad image and returns
    # its OCR text. Raises on any failure, so the job counts as failed.
    async def _scrape_ad(self, ad: DiscoveredAd) -> str:
        # A tab of our own, so it can always be closed (a popup missed by
        # expect_page could not be, see _parse_listing_html)
        ad_page = await self._context.new_page()
        try:
            await self._load_ad(ad_page, ad)

            # The largest wide image is the ad. The first wide one is usually
            # the site's 1280x200 banner at the top.
            all_images = ad_page.locator("img")
            img_locator = None
            largest_area = 0

            for count in range(await all_images.count()):
                candidate = all_images.nth(count)
                box = await candidate.bounding_box()
                if not box or box["width"] <= 500:
                    continue
                area = box["width"] * box["height"]
                if area > largest_area:
                    img_locator = candidate
                    largest_area = area

            if not img_locator:
                raise RuntimeError("could not find a large advertisement image")

            await img_locator.wait_for(state="visible", timeout=IMAGE_WAIT_TIMEOUT)
            screenshot_bytes = await img_locator.screenshot()
        finally:
            # Closed before OCR so the tab isn't held during Tesseract. A tab
            # left open by a failed step would stay alive for the rest of the
            # session, one more per failed job.
            try:
                await ad_page.close()
            except Exception as e:
                logger.warning(
                    f"TopJobs: Could not close ad tab for {ad.external_id}: {e}"
                )

        image = Image.open(io.BytesIO(screenshot_bytes)).convert("L")
        if image.width < 1400:
            scale = 1400 / image.width
            image = image.resize((int(image.width * scale), int(image.height * scale)))

        image = image.point(lambda x: 0 if x < 180 else 255, "1")
        return " ".join(pytesseract.image_to_string(image, lang=TESSERACT_LANG).split())

    # Opens each new ad, one at a time as before
    async def fetch_details(
        self, ads: List[DiscoveredAd], crawler_run_id: int
    ) -> AsyncIterator[Tuple[DiscoveredAd, dict]]:
        total = len(ads)
        logger.info(f"TopJobs: Opening {total} new ads.")
        self._jobs_in_session = 0
        self._consecutive_failures = 0

        for i, ad in enumerate(ads, start=1):
            await self._recycle_session_if_due()
            self._jobs_in_session += 1

            logger.info(
                f"TopJobs: Processing job {i}/{total} ({ad.external_id}): "
                f"{ad.data['title']} at {ad.data['employer']}"
            )
            try:
                await asyncio.sleep(AD_DELAY_SECONDS)
                ocr_text = await self._scrape_ad(ad)
            except Exception as e:
                logger.error(f"TopJobs: Failed to process {ad.external_id}: {e}")
                self._count_jobs(failed=1)
                self._consecutive_failures += 1
                continue

            self._consecutive_failures = 0
            self._count_jobs()
            # Outside the try so a failure while the caller handles the job
            # isn't logged and counted as a scraping failure
            yield (
                ad,
                {
                    "title": ad.data["title"],
                    "employer": ad.data["employer"],
                    "location": ad.data["location"],
                    "ocr_text": ocr_text,
                },
            )

    def parse_details(
        self, ad: DiscoveredAd, item: dict, crawler_run_id: int
    ) -> RawJobInput:
        return self._parser.parse_rule_based_fields(item, crawler_run_id)
