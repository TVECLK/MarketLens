"""IkmanCrawler on the incremental flow: discover reads the listing pages,
fetch_details opens only the new ads. The browser is a fake AsyncWebCrawler."""

from types import SimpleNamespace
from unittest.mock import MagicMock
from urllib.parse import parse_qs, urlsplit

import httpx
import pytest

from crawlers import CrawlIncompleteError
from crawlers.ikman_crawler import IkmanCrawler, ad_slug
from models import RawJobInput

RUN_ID = 7
LISTING = "https://ikman.lk/en/ads/sri-lanka/jobs"


def ad_link(slug, query=""):
    return {"href": f"/en/ad/{slug}{query}"}


def listing_page(*links, success=True):
    return SimpleNamespace(
        success=success,
        html="",
        links={"internal": [{"href": "/en/ads/sri-lanka/jobs?page=2"}, *links]},
    )


def detail_page(url, success=True, markdown="# Job"):
    return SimpleNamespace(
        url=url,
        success=success,
        markdown=SimpleNamespace(raw_markdown=markdown) if markdown else None,
        error_message=None if success else "boom",
    )


def ad_url(slug):
    return f"https://ikman.lk/en/ad/{slug}"


class _FakeBrowser:
    """Stands in for crawl4ai's AsyncWebCrawler. `pages` maps a listing page
    number to its result; page 1 also carries the ad count. Detail pages succeed
    unless their URL is in `failing`. arun_many answers in reverse order, as a
    real concurrent fetch may. Every listing URL asked for is kept in
    `listing_urls`."""

    instances = []

    def __init__(self, total_ads, pages, failing=()):
        self.total_ads = total_ads
        self.pages = pages
        self.failing = set(failing)
        self.opened = None
        self.closed = False
        self.listing_urls = []

    def __call__(self, config=None):
        _FakeBrowser.instances.append(self)
        return self

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        self.closed = True

    async def arun(self, url, config=None):
        self.listing_urls.append(url)
        parts = urlsplit(url)
        assert f"{parts.scheme}://{parts.netloc}{parts.path}" == LISTING
        page = int(parse_qs(parts.query)["page"][0])
        result = self.pages[page]
        if page == 1 and self.total_ads:
            text = f"Showing 1-25 of {self.total_ads:,} ads"
            return SimpleNamespace(
                success=result.success, html=text, links=result.links
            )
        return result

    async def arun_many(self, urls, config=None, dispatcher=None):
        self.opened = list(urls)

        async def results():
            for url in reversed(urls):
                yield detail_page(url, success=url not in self.failing)

        return results()


class _Backend:
    """/jobs/seen: the backend has the ads in `stored`. /jobs/batch-save: accepts
    every job."""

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


class _FakeParser:
    """Turns the markdown into a job without the real ikman parsing rules."""

    def parse_rule_based_fields(self, markdown, crawler_run_id):
        return RawJobInput(
            job_role="Engineer",
            description=markdown,
            crawler_run_id=crawler_run_id,
            source="ikman",
        )


@pytest.fixture
def browser(monkeypatch):
    def _install(total_ads, pages, failing=()):
        fake = _FakeBrowser(total_ads, pages, failing)
        monkeypatch.setattr("crawlers.ikman_crawler.AsyncWebCrawler", fake)
        return fake

    return _install


def make_crawler():
    crawler = IkmanCrawler()
    crawler._parser = _FakeParser()
    return crawler


async def crawl(crawler, backend):
    return await crawler.crawl_jobs(RUN_ID, backend, MagicMock())


# ---------- ad_slug ----------


@pytest.mark.parametrize(
    "href, slug",
    [
        ("/en/ad/warehouse-assistant-colombo-77", "warehouse-assistant-colombo-77"),
        ("/en/ad/driver-kandy-12?slot=top", "driver-kandy-12"),
        ("/en/ad/driver-kandy-12#photos", "driver-kandy-12"),
        ("/en/ad/driver-kandy-12/", "driver-kandy-12"),
        ("https://ikman.lk/en/ad/cook-galle-3?a=1", "cook-galle-3"),
        ("/en/ads/sri-lanka/jobs", ""),
        ("/en/ad/", ""),
    ],
)
def test_ad_slug(href, slug):
    assert ad_slug(href) == slug


# ---------- The crawl ----------


async def test_only_new_ads_are_opened_and_saved_with_their_slug(browser):
    fake = browser(
        total_ads=50,
        pages={
            1: listing_page(ad_link("a-1"), ad_link("b-2")),
            2: listing_page(ad_link("c-3", "?slot=top")),
        },
    )
    backend = _Backend(stored={"b-2"})

    result = await crawl(make_crawler(), backend)

    assert fake.opened == [ad_url("a-1"), "https://ikman.lk/en/ad/c-3?slot=top"]
    assert sorted(job["external_id"] for job in backend.saved) == ["a-1", "c-3"]
    assert result.ads_listed == 3
    assert result.ads_known == 1
    assert result.usable_jobs == 2


async def test_results_in_any_order_are_matched_to_their_ads(browser):
    browser(
        total_ads=25,
        pages={1: listing_page(ad_link("a-1"), ad_link("b-2"), ad_link("c-3"))},
    )
    backend = _Backend()

    await crawl(make_crawler(), backend)

    saved = {job["external_id"]: job["description"] for job in backend.saved}
    assert set(saved) == {"a-1", "b-2", "c-3"}


async def test_a_top_ad_on_every_page_is_opened_once(browser):
    fake = browser(
        total_ads=50,
        pages={
            1: listing_page(ad_link("top-1", "?slot=top"), ad_link("a-1")),
            2: listing_page(ad_link("top-1", "?slot=top"), ad_link("b-2")),
        },
    )

    result = await crawl(make_crawler(), _Backend())

    assert len(fake.opened) == 3
    assert result.ads_listed == 3


async def test_a_quiet_day_opens_no_ad_and_completes(browser):
    fake = browser(total_ads=25, pages={1: listing_page(ad_link("a-1"))})

    result = await crawl(make_crawler(), _Backend(stored={"a-1"}))

    assert fake.opened is None
    assert result.ads_known == 1


async def test_one_browser_is_used_and_closed(browser):
    _FakeBrowser.instances = []
    fake = browser(total_ads=25, pages={1: listing_page(ad_link("a-1"))})

    await crawl(make_crawler(), _Backend())

    assert _FakeBrowser.instances == [fake]
    assert fake.closed


async def test_a_failed_listing_page_makes_the_crawl_incomplete(browser):
    browser(
        total_ads=50,
        pages={1: listing_page(ad_link("a-1")), 2: listing_page(success=False)},
    )
    backend = _Backend()

    with pytest.raises(CrawlIncompleteError, match="Failed to fetch listing page 2"):
        await crawl(make_crawler(), backend)

    # The ads it did find are still saved
    assert [job["external_id"] for job in backend.saved] == ["a-1"]


async def test_a_missing_ad_count_makes_the_crawl_incomplete(browser):
    browser(total_ads=0, pages={1: listing_page(ad_link("a-1"))})

    with pytest.raises(CrawlIncompleteError, match="total ad count"):
        await crawl(make_crawler(), _Backend())


async def test_an_ad_that_fails_to_open_counts_as_failed(browser):
    browser(
        total_ads=25,
        pages={1: listing_page(*(ad_link(f"ad-{i}") for i in range(5)))},
        failing={ad_url("ad-0")},
    )
    backend = _Backend()

    result = await crawl(make_crawler(), backend)

    assert result.jobs_attempted == 5
    assert result.jobs_failed == 1
    assert "ad-0" not in {job["external_id"] for job in backend.saved}


async def test_listing_pages_with_no_ad_links_make_the_crawl_incomplete(browser):
    browser(total_ads=25, pages={1: listing_page()})

    with pytest.raises(CrawlIncompleteError, match="no ads were found"):
        await crawl(make_crawler(), _Backend())


# ---------- Listing URLs skip the CDN cache ----------


async def test_listing_urls_carry_one_cache_busting_value_per_run(browser, monkeypatch):
    clock = iter([1_000, 2_000])
    monkeypatch.setattr("crawlers.ikman_crawler.time.time", lambda: next(clock))
    crawler = make_crawler()

    first = browser(
        total_ads=50,
        pages={1: listing_page(ad_link("a-1")), 2: listing_page(ad_link("b-2"))},
    )
    await crawl(crawler, _Backend())
    second = browser(total_ads=25, pages={1: listing_page(ad_link("a-1"))})
    await crawl(crawler, _Backend())

    # The ad count and every page of a run share the run's value...
    assert first.listing_urls == [
        f"{LISTING}?page=1&t=1000",
        f"{LISTING}?page=1&t=1000",
        f"{LISTING}?page=2&t=1000",
    ]
    # ...and the next run gets a new one, so it never reads the last run's copy
    assert second.listing_urls == [
        f"{LISTING}?page=1&t=2000",
        f"{LISTING}?page=1&t=2000",
    ]
