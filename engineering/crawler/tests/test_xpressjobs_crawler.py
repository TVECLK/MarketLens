"""XpressJobsCrawler on the incremental flow: discover pages through the search
API, fetch_details calls the details API only for the new jobs. The site and
the backend are a fake HTTP client."""

from unittest.mock import AsyncMock, MagicMock

import httpx
import pytest

from crawlers import CrawlIncompleteError
from crawlers.xpressjobs_crawler import XpressJobsCrawler

RUN_ID = 7


def ok(body):
    response = MagicMock(spec=httpx.Response)
    response.status_code = 200
    response.raise_for_status.return_value = None
    response.json.return_value = body
    return response


def failed(status):
    response = MagicMock(spec=httpx.Response)
    response.status_code = status
    response.text = "error"
    response.raise_for_status.side_effect = httpx.HTTPStatusError(
        "error", request=MagicMock(), response=response
    )
    return response


def job(job_id, title="Engineer"):
    """A search result entry; the API gives jobId as a number."""
    return {"jobId": job_id, "jobTitle": title}


class _Site:
    """The search API serves `pages` in order and then an empty page (or the
    responses given instead of a page). The details API answers for every job
    but those in `failing`, and keeps the ids it was asked for in `opened`.
    /jobs/seen: the backend has the ids in `stored`. /jobs/batch-save accepts
    every job."""

    def __init__(self, pages, stored=(), failing=()):
        self.pages = iter(list(pages) + [[]])
        self.stored = set(stored)
        self.failing = set(failing)
        self.opened = []
        self.saved = []
        self.get = AsyncMock(side_effect=self._get)
        self.post = AsyncMock(side_effect=self._post)

    async def _get(self, url, **kwargs):
        if "searchJobs" in url:
            page = next(self.pages)
            return page if isinstance(page, MagicMock) else ok(page)
        job_id = int(url.split("jobId=")[1])
        self.opened.append(job_id)
        if job_id in self.failing:
            return failed(500)
        return ok(
            {
                "jobTitle": f"Engineer {job_id}",
                "jobItem": {"organizationName": "Acme", "locations": "Colombo"},
                "jobInfo": "<p>Builds things</p>",
            }
        )

    async def _post(self, url, json=None, auth=None):
        if url.endswith("/jobs/seen"):
            unknown = [i for i in json["external_ids"] if i not in self.stored]
            return ok({"unknown_ids": unknown})
        self.saved.extend(json)
        return ok({"failed_jobs": []})


@pytest.fixture(autouse=True)
def no_sleep(monkeypatch):
    monkeypatch.setattr("crawlers.xpressjobs_crawler.asyncio.sleep", AsyncMock())


async def crawl(site, crawler=None):
    crawler = crawler or XpressJobsCrawler()
    return await crawler.crawl_jobs(RUN_ID, site, MagicMock())


async def test_only_new_jobs_are_fetched_and_saved_with_their_id():
    site = _Site([[job(1), job(2)], [job(3)]], stored={"2"})

    result = await crawl(site)

    assert site.opened == [1, 3]
    saved = {j["external_id"]: j for j in site.saved}
    assert set(saved) == {"1", "3"}
    assert saved["1"]["job_role"] == "Engineer 1"
    assert saved["1"]["employer"] == "Acme"
    assert saved["1"]["description"] == "Builds things"
    assert result.ads_listed == 3
    assert result.ads_known == 1
    assert result.usable_jobs == 2


async def test_a_job_that_moves_to_the_next_page_is_fetched_once():
    # A new job pushed job 2 from the end of page 1 to the start of page 2
    site = _Site([[job(1), job(2)], [job(2), job(3)]])

    result = await crawl(site)

    assert site.opened == [1, 2, 3]
    assert result.ads_listed == 3


async def test_a_quiet_day_fetches_no_details_and_completes():
    site = _Site([[job(1), job(2)]], stored={"1", "2"})

    result = await crawl(site)

    assert site.opened == []
    assert result.ads_known == 2


async def test_an_entry_without_a_job_id_is_one_failed_job_not_a_crash():
    site = _Site([[job(1), {"jobTitle": "no id"}, "garbage", job(3)]])

    result = await crawl(site)

    assert sorted(j["external_id"] for j in site.saved) == ["1", "3"]
    assert (result.jobs_attempted, result.jobs_failed) == (4, 2)


async def test_a_job_whose_details_fail_counts_as_failed():
    site = _Site([[job(i) for i in range(1, 6)]], failing={1})

    result = await crawl(site)

    assert (result.jobs_attempted, result.jobs_failed) == (5, 1)
    assert "1" not in {j["external_id"] for j in site.saved}


async def test_a_failed_listing_page_makes_the_crawl_incomplete():
    site = _Site([[job(1)], failed(503)])

    with pytest.raises(CrawlIncompleteError, match="Error fetching page 2"):
        await crawl(site)

    # The jobs it did find are still saved
    assert [j["external_id"] for j in site.saved] == ["1"]


async def test_an_empty_first_page_makes_the_crawl_incomplete():
    with pytest.raises(CrawlIncompleteError, match="no ads were found"):
        await crawl(_Site([]))


async def test_the_site_client_is_not_kept_after_the_crawl():
    crawler = XpressJobsCrawler()

    await crawl(_Site([[job(1)]]), crawler)

    assert crawler._client is None
