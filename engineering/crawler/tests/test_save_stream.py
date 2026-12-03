from unittest.mock import AsyncMock, MagicMock

import httpx
import pytest

from crawlers import BaseJobCrawler, CrawlIncompleteError, RoosterCrawler
from crawlers.xpressjobs_crawler import XpressJobsCrawler
from models import RawJobInput
from parsers import BaseJobParser

ROOSTER_URL = "https://api.rooster.jobs/jobSearch/jobs/search"


class _FakeParser(BaseJobParser):
    def parse_rule_based_fields(self, *args, **kwargs):
        raise NotImplementedError


class _Crawler(BaseJobCrawler):
    SOURCE_NAME = "fake"

    def __init__(self):
        super().__init__()
        self._parser = _FakeParser(self.SOURCE_NAME)

    async def crawl_jobs(self, crawler_run_id, async_client, thunder_auth):
        raise NotImplementedError


def ok_response(body):
    response = MagicMock(spec=httpx.Response)
    response.status_code = 200
    response.raise_for_status.return_value = None
    response.json.return_value = body
    return response


def backend_client():
    """Accepts every batch-save and records the batches it received."""
    client = MagicMock()
    client.batches = []

    async def post(url, **kwargs):
        client.batches.append(kwargs["json"])
        return ok_response({"failed_jobs": []})

    client.post = AsyncMock(side_effect=post)
    return client


def parse(n: int) -> RawJobInput:
    return RawJobInput(
        job_id=f"job-{n}",
        job_role=f"Engineer {n}",
        description="Builds things",
        crawler_run_id=1,
        source="Fake",
    )


def saved_ids(client) -> list[str]:
    return [job["job_id"] for batch in client.batches for job in batch]


async def numbers(count: int, then_raise: Exception | None = None):
    for n in range(1, count + 1):
        yield n
    if then_raise is not None:
        raise then_raise


# ---------- _save_stream ----------


async def test_save_stream_saves_in_full_batches_and_then_the_rest(monkeypatch):
    monkeypatch.setattr("crawlers.base_crawler.BATCH_SIZE", 10)
    client = backend_client()

    usable = await _Crawler()._save_stream(numbers(23), parse, client, MagicMock())

    assert usable == 23
    assert [len(batch) for batch in client.batches] == [10, 10, 3]


async def test_save_stream_saves_the_partial_batch_when_the_stream_raises(monkeypatch):
    monkeypatch.setattr("crawlers.base_crawler.BATCH_SIZE", 10)
    client = backend_client()

    with pytest.raises(KeyError):
        await _Crawler()._save_stream(
            numbers(17, then_raise=KeyError("jobId")), parse, client, MagicMock()
        )

    # 1-10 went out as a full batch; 11-17 must not be lost
    assert saved_ids(client) == [f"job-{n}" for n in range(1, 18)]


async def test_save_stream_saves_the_partial_batch_when_parsing_raises(monkeypatch):
    monkeypatch.setattr("crawlers.base_crawler.BATCH_SIZE", 10)
    client = backend_client()

    def parse_until_4(n):
        if n == 4:
            raise AttributeError("parser bug")
        return parse(n)

    with pytest.raises(AttributeError):
        await _Crawler()._save_stream(numbers(9), parse_until_4, client, MagicMock())

    assert saved_ids(client) == ["job-1", "job-2", "job-3"]


async def test_save_stream_skips_malformed_jobs(monkeypatch):
    client = backend_client()

    def parse_bad_2(n):
        # crawler_run_id must be > 0, so this raises a ValidationError
        return parse(n) if n != 2 else RawJobInput(crawler_run_id=0, source="Fake")

    usable = await _Crawler()._save_stream(numbers(3), parse_bad_2, client, MagicMock())

    assert usable == 2
    assert saved_ids(client) == ["job-1", "job-3"]


# ---------- Rooster: malformed pages and jobs ----------


@pytest.fixture(autouse=True)
def no_sleep(monkeypatch):
    monkeypatch.setattr("crawlers.rooster_crawler.asyncio.sleep", AsyncMock())
    monkeypatch.setattr("crawlers.xpressjobs_crawler.asyncio.sleep", AsyncMock())


def rooster_job(n: int) -> dict:
    return {
        "company_name": f"Acme {n}",
        "title": f"Engineer {n}",
        "location": "Colombo",
        "description": f"Builds thing {n}",
    }


def rooster_client(pages: list):
    responses = iter(pages)
    client = backend_client()
    save = client.post.side_effect

    async def post(url, **kwargs):
        if url == ROOSTER_URL:
            return ok_response(next(responses))
        return await save(url, **kwargs)

    client.post = AsyncMock(side_effect=post)
    return client


async def test_rooster_null_data_is_a_failed_page_not_a_crash():
    client = rooster_client(
        [
            {"body": {"count": 40, "data": []}},  # initial call: 2 pages
            {"body": {"count": 40, "data": None}},  # page 1: data is null
            {"body": {"count": 40, "data": [rooster_job(1), rooster_job(2)]}},
        ]
    )

    with pytest.raises(CrawlIncompleteError, match="page 1"):
        await RoosterCrawler().crawl_jobs(1, client, MagicMock())

    # page 2 was still crawled and saved
    assert sum(len(batch) for batch in client.batches) == 2


async def test_rooster_entry_that_is_not_an_object_is_one_failed_job():
    jobs = [rooster_job(1), "garbage", rooster_job(2)]
    client = rooster_client(
        [{"body": {"count": 3, "data": jobs}}, {"body": {"count": 3, "data": jobs}}]
    )
    crawler = RoosterCrawler()

    await crawler.crawl_jobs(1, client, MagicMock())

    assert sum(len(batch) for batch in client.batches) == 2
    assert (crawler._jobs_attempted, crawler._jobs_failed) == (3, 1)


# ---------- XpressJobs: listing entries without a jobId ----------


def xpress_client(listing_pages: list):
    """Serves the listing pages in order, then an empty page, and the same
    details for every job."""
    pages = iter(listing_pages + [[]])
    client = backend_client()

    async def get(url, **kwargs):
        if "searchJobs" in url:
            return ok_response(next(pages))
        return ok_response(
            {
                "jobTitle": "Engineer",
                "jobItem": {"organizationName": "Acme", "locations": "Colombo"},
                "jobInfo": "<p>Builds things</p>",
            }
        )

    client.get = AsyncMock(side_effect=get)
    return client


async def test_xpress_entry_without_job_id_is_one_failed_job_not_a_crash():
    client = xpress_client(
        [[{"jobId": 1, "jobTitle": "A"}, {"jobTitle": "no id"}, {"jobId": 3}]]
    )
    crawler = XpressJobsCrawler()

    await crawler.crawl_jobs(1, client, MagicMock())

    assert sum(len(batch) for batch in client.batches) == 2
    assert (crawler._jobs_attempted, crawler._jobs_failed) == (3, 1)
