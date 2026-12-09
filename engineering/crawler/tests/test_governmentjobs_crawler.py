"""GovernmentJobsCrawler on the incremental flow: discover reads the listing
pages, fetch_details opens the image page and runs OCR only for the new
vacancies. The browser is a fake AsyncWebCrawler and OCR is replaced."""

from types import SimpleNamespace
from unittest.mock import MagicMock

import httpx
import pytest

from crawlers import CrawlIncompleteError
from crawlers.governmentjobs_crawler import GovernmentJobsCrawler, vacancy_id

RUN_ID = 7
SITE = "https://governmentjobs.lk/"
IMAGE_SRC = "https://s3.amazonaws.com/mytutor.lk/vacancy/{}.jpg"


def vacancy(vid, title="Engineer", employer="Ministry of Works", languages=("en",)):
    """One vacancy box as the listing page shows it (layout as of Dec 2026)."""
    images = "".join(
        f'<a href="image-view.php?vid={vid}&type={lang}">{lang}</a>'
        for lang in languages
    )
    return (
        '<div class="grid-view product">'
        f'<a href="vacancy_details.php?aid={vid}"><h5><strong>{title}</strong></h5></a>'
        f'<a href="index.php?gid={vid}&vtag={employer}">{employer}</a>'
        f"{images}</div>"
    )


def listing_page(*vacancies, pages=1):
    html = (
        '<div class="category-results">'
        f'<p class="paginate">Page: 1 of {pages}</p>{"".join(vacancies)}</div>'
    )
    return SimpleNamespace(success=True, html=html, error_message=None)


def image_page(vid):
    html = f'<div class="page-content"><img src="{IMAGE_SRC.format(vid)}"></div>'
    return SimpleNamespace(success=True, html=html, error_message=None)


FAILED = SimpleNamespace(success=False, html=None, error_message="boom")


class _FakeBrowser:
    """Stands in for crawl4ai's AsyncWebCrawler. `pages` maps a listing page
    number to its result; an image page succeeds unless its vid is in
    `failing`. Every image page opened is kept in `opened`."""

    def __init__(self, pages, failing=()):
        self.pages = pages
        self.failing = set(failing)
        self.opened = []
        self.closed = False

    def __call__(self, config=None):
        return self

    async def __aenter__(self):
        return self

    async def __aexit__(self, *exc):
        self.closed = True

    async def arun(self, url, config=None):
        if url.startswith(SITE + "index.php"):
            page = int(url.split("page=")[1].split("&")[0])
            return self.pages[page]
        assert url.startswith(SITE + "image-view.php")
        vid = vacancy_id(url)
        self.opened.append(vid)
        return FAILED if vid in self.failing else image_page(vid)


class _Backend:
    """/jobs/seen: the backend has the vacancies in `stored`. /jobs/batch-save:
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


@pytest.fixture
def browser(monkeypatch):
    async def fake_ocr(self, image_url):
        return f"OCR of {image_url}"

    monkeypatch.setattr(GovernmentJobsCrawler, "_perform_ocr", fake_ocr)

    def _install(pages, failing=()):
        fake = _FakeBrowser(pages, failing)
        monkeypatch.setattr("crawlers.governmentjobs_crawler.AsyncWebCrawler", fake)
        return fake

    return _install


async def crawl(backend):
    return await GovernmentJobsCrawler().crawl_jobs(RUN_ID, backend, MagicMock())


# ---------- vacancy_id ----------


@pytest.mark.parametrize(
    "href, vid",
    [
        ("image-view.php?vid=lpyklac=&type=en", "lpyklac="),
        ("image-view.php?vid=lpyklac=&type=si", "lpyklac="),
        ("https://governmentjobs.lk/image-view.php?type=en&vid=lpykk6g=", "lpykk6g="),
        ("image-view.php?type=en", ""),
        ("image-view.php?vid=&type=en", ""),
    ],
)
def test_vacancy_id(href, vid):
    assert vacancy_id(href) == vid


# ---------- The crawl ----------


async def test_only_new_vacancies_are_opened_and_saved_with_their_id(browser):
    fake = browser(
        {
            1: listing_page(
                vacancy("a=", title="Driver", employer="Department of Prisons"),
                vacancy("b="),
                pages=2,
            ),
            2: listing_page(vacancy("c="), pages=2),
        }
    )
    backend = _Backend(stored={"b="})

    result = await crawl(backend)

    assert fake.opened == ["a=", "c="]
    saved = {job["external_id"]: job for job in backend.saved}
    assert set(saved) == {"a=", "c="}
    assert saved["a="]["job_role"] == "Driver"
    assert saved["a="]["employer"] == "Department of Prisons"
    assert saved["a="]["description"] == f"OCR of {IMAGE_SRC.format('a=')}"
    assert result.ads_listed == 3
    assert result.ads_known == 1
    assert result.usable_jobs == 2


async def test_a_vacancy_in_two_languages_is_one_ad(browser):
    fake = browser({1: listing_page(vacancy("a=", languages=("si", "en")))})
    backend = _Backend()

    result = await crawl(backend)

    assert fake.opened == ["a="]
    assert [job["external_id"] for job in backend.saved] == ["a="]
    assert result.ads_listed == 1


async def test_a_quiet_day_opens_nothing_and_completes(browser):
    fake = browser({1: listing_page(vacancy("a="), vacancy("b="))})

    result = await crawl(_Backend(stored={"a=", "b="}))

    assert fake.opened == []
    assert result.ads_known == 2
    assert fake.closed


async def test_a_vacancy_without_an_image_page_counts_as_failed(browser):
    no_image = vacancy("x=", languages=())
    browser({1: listing_page(no_image, *(vacancy(f"v{i}=") for i in range(9)))})

    result = await crawl(_Backend())

    assert result.ads_listed == 9
    assert result.jobs_attempted == 10
    assert result.jobs_failed == 1


async def test_a_vacancy_that_fails_to_open_counts_as_failed(browser):
    browser({1: listing_page(*(vacancy(f"v{i}=") for i in range(5)))}, failing={"v0="})
    backend = _Backend()

    result = await crawl(backend)

    assert result.jobs_attempted == 5
    assert result.jobs_failed == 1
    assert "v0=" not in {job["external_id"] for job in backend.saved}


async def test_a_failed_listing_page_makes_the_crawl_incomplete(browser):
    browser({1: listing_page(vacancy("a="), pages=2), 2: FAILED})
    backend = _Backend()

    with pytest.raises(CrawlIncompleteError, match="Failed to fetch listing page 2"):
        await crawl(backend)

    # The vacancies it did find are still saved
    assert [job["external_id"] for job in backend.saved] == ["a="]


async def test_a_failed_first_page_makes_the_crawl_incomplete(browser):
    browser({1: FAILED})

    with pytest.raises(CrawlIncompleteError, match="first listing page"):
        await crawl(_Backend())


async def test_a_missing_pagination_makes_the_crawl_incomplete(browser):
    page = SimpleNamespace(success=True, html=vacancy("a="), error_message=None)
    browser({1: page})

    with pytest.raises(CrawlIncompleteError, match="pagination element"):
        await crawl(_Backend())


async def test_a_listing_page_without_vacancies_makes_the_crawl_incomplete(browser):
    browser({1: listing_page()})

    with pytest.raises(CrawlIncompleteError, match="No jobs found on listing page 1"):
        await crawl(_Backend())
