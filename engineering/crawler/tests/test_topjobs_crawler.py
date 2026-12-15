"""TopJobsCrawler on the incremental flow: discover reads the listing pages,
fetch_details opens the ad and runs OCR only for the new jobs. The browser is a
fake Playwright, the listing pages are served by a fake, and opening an ad
(_scrape_ad) is replaced."""

from unittest.mock import AsyncMock, MagicMock
from urllib.parse import parse_qs, urlsplit

import httpx
import pytest

import crawlers.topjobs_crawler as topjobs
from crawlers import CrawlIncompleteError
from crawlers.topjobs_crawler import TopJobsCrawler

RUN_ID = 7


def row(job_number, position=0, title="Engineer", employer="Acme", location="Colombo"):
    """One listing row as topjobs serves it (layout as of Dec 2026)."""
    onclick = f"createAlert('{position}','DEFZZZ','{job_number}','DEFZZZ','tok')"
    return (
        f'<tr id="tr{position}" onclick="{onclick}">'
        f"<td>{position + 1}</td><td>{job_number.lstrip('0')}</td>"
        f"<td><span>{job_number}</span><h2>{title}</h2><h1>{employer}</h1></td>"
        "<td>Please refer the vacancy</td><td>Sun Dec 06 2026</td>"
        f"<td>Sun Dec 20 2026</td><td>{location}</td></tr>"
    )


def listing_page(*rows, pages=1):
    return (
        '<div class="pagin-block"><!-- 1 - 1000 of 4723 job(s) in -->'
        f" {pages} page(s)</div><table>{''.join(rows)}</table>"
    )


class _FakeContext:
    def __init__(self, browser):
        self.browser = browser
        self.closed = False

    async def route(self, pattern, handler):
        pass

    async def close(self):
        self.closed = True


class _FakeBrowser:
    def __init__(self):
        self.contexts = []
        self.closed = False

    async def new_context(self, user_agent=None):
        context = _FakeContext(self)
        self.contexts.append(context)
        return context

    async def close(self):
        self.closed = True


class _FakePlaywright:
    def __init__(self, browser):
        self.chromium = MagicMock()
        self.chromium.launch = AsyncMock(return_value=browser)

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        pass


class _Backend:
    """/jobs/seen: the backend has the jobs in `stored`. /jobs/batch-save:
    accepts every job."""

    def __init__(self, stored=()):
        self.stored = set(stored)
        self.saved = []

    async def post(self, url, json=None, auth=None):
        response = MagicMock(spec=httpx.Response)
        response.raise_for_status.return_value = None
        if url.endswith("/jobs/seen"):
            unknown = [i for i in json["external_ids"] if i not in self.stored]
            response.json.return_value = {"unknown_ids": unknown}
        else:
            self.saved.extend(json)
            response.json.return_value = {"failed_jobs": []}
        return response


class _Site:
    """Serves the listing pages (a page that is an exception is raised), and
    stands in for opening an ad: it returns the ad's OCR text, or raises for
    the job numbers in `failing`. The ads opened are kept in `opened`."""

    def __init__(self, pages, failing=()):
        self.pages = pages
        self.failing = set(failing)
        self.opened = []
        self.browser = _FakeBrowser()

    async def fetch_listing(self, page_num):
        page = self.pages[page_num]
        if isinstance(page, Exception):
            raise page
        return page

    async def scrape_ad(self, ad):
        self.opened.append(ad)
        if ad.external_id in self.failing:
            raise RuntimeError("could not find a large advertisement image")
        return f"OCR of {ad.external_id}"


@pytest.fixture
def site(monkeypatch):
    monkeypatch.setattr(topjobs.asyncio, "sleep", AsyncMock())

    def _install(pages, failing=()):
        fake = _Site(pages, failing)
        monkeypatch.setattr(
            topjobs, "async_playwright", lambda: _FakePlaywright(fake.browser)
        )
        monkeypatch.setattr(TopJobsCrawler, "_fetch_listing", fake.fetch_listing)
        monkeypatch.setattr(TopJobsCrawler, "_scrape_ad", fake.scrape_ad)
        return fake

    return _install


async def crawl(backend, crawler=None):
    crawler = crawler or TopJobsCrawler()
    return await crawler.crawl_jobs(RUN_ID, backend, MagicMock())


# ---------- Listing rows ----------


def test_a_row_becomes_an_ad_with_its_job_number_and_ad_url():
    crawler = TopJobsCrawler()
    html = listing_page(
        row("0001579266", position=4, title="HR Executive", employer="ECO 360")
    )

    (ad,) = crawler._parse_listing_html(html, page_num=2)

    assert ad.external_id == "0001579266"
    assert ad.data["title"] == "HR Executive"
    assert ad.data["employer"] == "ECO 360"
    assert ad.data["location"] == "Colombo"
    assert ad.data["listing_url"].endswith("&pageNo=2")
    query = parse_qs(urlsplit(ad.data["ad_url"]).query)
    assert query["jc"] == ["0001579266"]
    assert query["rid"] == ["4"]
    assert query["ac"] == query["ec"] == ["DEFZZZ"]


def test_a_row_with_an_unreadable_onclick_counts_as_failed():
    crawler = TopJobsCrawler()
    bad = row("0000000001").replace("createAlert('0'", "createAlert(0")
    bad = bad.replace(",'DEFZZZ','0000000001','DEFZZZ','tok'", "")

    ads = crawler._parse_listing_html(listing_page(bad, row("0000000002")), 1)

    assert [ad.external_id for ad in ads] == ["0000000002"]
    assert (crawler._jobs_attempted, crawler._jobs_failed) == (1, 1)


def test_the_page_count_is_read_from_the_html_as_served():
    crawler = TopJobsCrawler()

    assert crawler._get_total_pages(listing_page(pages=5)) == 5
    assert crawler._page_errors == []


# ---------- The crawl ----------


async def test_only_new_jobs_are_opened_and_saved_with_their_job_number(site):
    fake = site(
        {
            1: listing_page(row("001", 0, title="Driver"), row("002", 1), pages=2),
            2: listing_page(row("003", 0), pages=2),
        }
    )
    backend = _Backend(stored={"002"})

    result = await crawl(backend)

    assert [ad.external_id for ad in fake.opened] == ["001", "003"]
    saved = {job["external_id"]: job for job in backend.saved}
    assert set(saved) == {"001", "003"}
    assert saved["001"]["job_role"] == "Driver"
    assert saved["001"]["employer"] == "Acme"
    assert saved["001"]["location"] == "Colombo"
    assert saved["001"]["description"] == "OCR of 001"
    assert result.ads_listed == 3
    assert result.ads_known == 1
    assert result.usable_jobs == 2


async def test_a_quiet_day_opens_no_ad_and_completes(site):
    fake = site({1: listing_page(row("001"), row("002", 1))})

    result = await crawl(_Backend(stored={"001", "002"}))

    assert fake.opened == []
    assert result.ads_known == 2


async def test_an_ad_that_fails_counts_as_failed(site):
    site({1: listing_page(*(row(f"00{i}", i) for i in range(5)))}, failing={"000"})
    backend = _Backend()

    result = await crawl(backend)

    assert (result.jobs_attempted, result.jobs_failed) == (5, 1)
    assert "000" not in {job["external_id"] for job in backend.saved}


async def test_the_browser_and_the_last_session_are_closed(site):
    fake = site({1: listing_page(row("001"))})
    crawler = TopJobsCrawler()

    await crawl(_Backend(), crawler)

    assert fake.browser.closed
    assert all(context.closed for context in fake.browser.contexts)
    assert crawler._context is None


async def test_a_failed_listing_page_makes_the_crawl_incomplete(site):
    site({1: listing_page(row("001"), pages=2), 2: httpx.ConnectError("down")})
    backend = _Backend()

    with pytest.raises(CrawlIncompleteError, match="Failed to load listing page 2"):
        await crawl(backend)

    # The jobs it did find are still saved
    assert [job["external_id"] for job in backend.saved] == ["001"]


async def test_a_failed_first_page_makes_the_crawl_incomplete(site):
    site({1: httpx.ConnectError("down")})

    with pytest.raises(CrawlIncompleteError, match="first listing page"):
        await crawl(_Backend())


async def test_a_missing_page_count_makes_the_crawl_incomplete(site):
    site({1: f"<table>{row('001')}</table>"})

    with pytest.raises(CrawlIncompleteError, match="pagination text"):
        await crawl(_Backend())


async def test_a_listing_page_without_rows_makes_the_crawl_incomplete(site):
    site({1: listing_page()})

    with pytest.raises(CrawlIncompleteError, match="No jobs found on listing page 1"):
        await crawl(_Backend())


# ---------- Fresh browser sessions ----------


async def test_a_fresh_session_is_started_every_browser_recycle_after_jobs(
    site, monkeypatch
):
    monkeypatch.setattr(topjobs, "BROWSER_RECYCLE_AFTER", 2)
    fake = site({1: listing_page(*(row(f"00{i}", i) for i in range(5)))})

    await crawl(_Backend())

    # One at the start, then one after jobs 2 and 4
    assert len(fake.browser.contexts) == 3


async def test_a_fresh_session_is_started_after_failures_in_a_row(site, monkeypatch):
    monkeypatch.setattr(topjobs, "MAX_CONSECUTIVE_FAILURES", 2)
    fake = site(
        {1: listing_page(*(row(f"00{i}", i) for i in range(10)))},
        failing={"000", "001"},
    )

    await crawl(_Backend())

    assert len(fake.browser.contexts) == 2


# ---------- Listing fetch retries ----------


async def test_a_listing_page_is_retried_before_it_fails(monkeypatch):
    monkeypatch.setattr(topjobs.asyncio, "sleep", AsyncMock())
    ok = MagicMock(spec=httpx.Response)
    ok.raise_for_status.return_value = None
    ok.text = "<html/>"
    crawler = TopJobsCrawler()
    crawler._http = MagicMock()
    crawler._http.get = AsyncMock(side_effect=[httpx.ReadTimeout("slow"), ok])

    assert await crawler._fetch_listing(1) == "<html/>"
    assert crawler._http.get.await_count == 2


async def test_a_listing_page_fails_after_its_last_attempt(monkeypatch):
    monkeypatch.setattr(topjobs.asyncio, "sleep", AsyncMock())
    crawler = TopJobsCrawler()
    crawler._http = MagicMock()
    crawler._http.get = AsyncMock(side_effect=httpx.ReadTimeout("slow"))

    with pytest.raises(httpx.ReadTimeout):
        await crawler._fetch_listing(1)
    assert crawler._http.get.await_count == topjobs.LISTING_FETCH_ATTEMPTS
