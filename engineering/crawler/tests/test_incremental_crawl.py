"""The incremental crawl of the base crawl_jobs: discover, check in with the
backend (/jobs/seen), then open and save only the ads it does not have."""

from contextlib import asynccontextmanager
from unittest.mock import MagicMock

import httpx
import pytest

from crawlers import BaseJobCrawler, CrawlIncompleteError
from crawlers.base_crawler import MAX_RETRIES, DiscoveredAd
from models import RawJobInput
from parsers import BaseJobParser
from utils import ThunderTokenError

SOURCE = "fake"
RUN_ID = 7


class _FakeParser(BaseJobParser):
    def parse_rule_based_fields(self, *args, **kwargs):
        raise NotImplementedError


class _Crawler(BaseJobCrawler):
    """Lists the given ads and "opens" an ad by returning its data. Records what
    happened, in order, in `events`."""

    SOURCE_NAME = SOURCE

    def __init__(self, ads, fail_ids=(), events=None):
        super().__init__()
        self._parser = _FakeParser(self.SOURCE_NAME)
        self._ads = ads
        self._fail_ids = set(fail_ids)
        self.events = events if events is not None else []
        self.opened = None

    @asynccontextmanager
    async def _session(self):
        self.events.append("session open")
        try:
            yield
        finally:
            self.events.append("session closed")

    def session(self):
        return self._session()

    async def discover(self):
        for ad in self._ads:
            self.events.append(f"listed {str(ad.external_id).strip()}")
            yield ad

    async def fetch_details(self, ads, crawler_run_id):
        self.opened = [ad.external_id for ad in ads]
        for ad in ads:
            if ad.external_id in self._fail_ids:
                self._count_jobs(failed=1)
                continue
            self._count_jobs()
            yield ad, ad.data

    def parse_details(self, ad, item, crawler_run_id):
        return RawJobInput(
            job_role=item.get("title", ""),
            description=item.get("description", ""),
            crawler_run_id=crawler_run_id,
            source=self.source_name,
        )


def ad(external_id, title="Engineer", description="Builds things"):
    return DiscoveredAd(
        external_id=external_id, data={"title": title, "description": description}
    )


def ok_response(body):
    response = MagicMock(spec=httpx.Response)
    response.status_code = 200
    response.raise_for_status.return_value = None
    response.json.return_value = body
    return response


def error_response(status_code, text="error"):
    response = MagicMock(spec=httpx.Response)
    response.status_code = status_code
    response.text = text
    request = httpx.Request("POST", "https://backend.test/jobs/seen")
    response.raise_for_status.side_effect = httpx.HTTPStatusError(
        f"{status_code} error", request=request, response=response
    )
    return response


class _Backend:
    """A fake backend client. /jobs/seen answers with the sent ids that are not in
    `stored`, unless `seen_answers` scripts the answers (a response or an
    exception per call). /jobs/batch-save accepts every job."""

    def __init__(self, stored=(), seen_answers=None, events=None):
        self.stored = set(stored)
        self.seen_answers = list(seen_answers) if seen_answers is not None else None
        self.events = events if events is not None else []
        self.check_ins = []
        self.saved = []

    async def post(self, url, json=None, auth=None):
        if url.endswith("/jobs/seen"):
            self.check_ins.append(json)
            self.events.append(f"check-in {json['external_ids']}")
            if self.seen_answers is not None:
                answer = self.seen_answers.pop(0)
                if isinstance(answer, Exception):
                    raise answer
                return answer
            unknown = [i for i in json["external_ids"] if i not in self.stored]
            return ok_response(
                {
                    "known": len(json["external_ids"]) - len(unknown),
                    "unknown_ids": unknown,
                }
            )
        if url.endswith("/jobs/batch-save"):
            self.saved.extend(json)
            return ok_response({"failed_jobs": []})
        raise AssertionError(f"unexpected POST {url}")


async def crawl(crawler, backend):
    return await crawler.crawl_jobs(RUN_ID, backend, MagicMock())


# ---------- What is opened and saved ----------


async def test_only_the_ads_the_backend_does_not_have_are_opened_and_saved():
    crawler = _Crawler([ad("a"), ad("b"), ad("c"), ad("d")])
    backend = _Backend(stored={"a", "c"})

    result = await crawl(crawler, backend)

    assert crawler.opened == ["b", "d"]
    assert [job["external_id"] for job in backend.saved] == ["b", "d"]
    assert all(job["crawler_run_id"] == RUN_ID for job in backend.saved)
    assert result.ads_listed == 4
    assert result.ads_known == 2
    assert result.usable_jobs == 2
    assert result.jobs_attempted == 2


async def test_the_check_in_sends_the_run_the_source_and_the_ids():
    backend = _Backend()

    await crawl(_Crawler([ad("a"), ad("b")]), backend)

    assert backend.check_ins == [
        {"crawler_run_id": RUN_ID, "source": SOURCE, "external_ids": ["a", "b"]}
    ]


async def test_a_quiet_day_with_nothing_new_completes_without_opening_anything():
    crawler = _Crawler([ad("a"), ad("b")])
    backend = _Backend(stored={"a", "b"})

    result = await crawl(crawler, backend)

    assert crawler.opened is None
    assert backend.saved == []
    assert result.ads_listed == 2
    assert result.ads_known == 2
    assert result.usable_jobs == 0


async def test_no_ads_on_the_listing_pages_is_an_incomplete_crawl():
    backend = _Backend()

    with pytest.raises(CrawlIncompleteError, match="no ads were found"):
        await crawl(_Crawler([]), backend)

    assert backend.check_ins == []


async def test_repeated_ids_are_checked_in_and_opened_once():
    crawler = _Crawler([ad("a"), ad("b"), ad("a"), ad(" b ")])
    backend = _Backend()

    result = await crawl(crawler, backend)

    assert backend.check_ins[0]["external_ids"] == ["a", "b"]
    assert crawler.opened == ["a", "b"]
    assert result.ads_listed == 2


async def test_ids_are_trimmed_before_check_in_and_saving():
    crawler = _Crawler([ad("  a\n")])
    backend = _Backend()

    await crawl(crawler, backend)

    assert backend.check_ins[0]["external_ids"] == ["a"]
    assert backend.saved[0]["external_id"] == "a"


@pytest.mark.parametrize("bad_id", ["", "   ", "x" * 256, None])
async def test_an_ad_with_an_invalid_id_is_a_failed_job_and_is_not_sent(bad_id):
    ads = [ad("a")] + [DiscoveredAd(external_id=bad_id, data={})]
    crawler = _Crawler(ads)
    backend = _Backend()

    result = await crawl(crawler, backend)

    assert backend.check_ins[0]["external_ids"] == ["a"]
    assert result.ads_listed == 1
    assert result.jobs_attempted == 2
    assert result.jobs_failed == 1


async def test_only_invalid_ids_is_an_incomplete_crawl():
    with pytest.raises(CrawlIncompleteError, match="no ads were found"):
        await crawl(_Crawler([DiscoveredAd(external_id="", data={})]), _Backend())


async def test_the_job_gets_the_ads_id_even_if_parse_details_sets_another():
    class _WrongIdCrawler(_Crawler):
        def parse_details(self, ad, item, crawler_run_id):
            job = super().parse_details(ad, item, crawler_run_id)
            return job.model_copy(update={"external_id": "wrong"})

    backend = _Backend()

    await crawl(_WrongIdCrawler([ad("a")]), backend)

    assert backend.saved[0]["external_id"] == "a"


async def test_a_malformed_job_is_skipped_and_the_others_are_saved():
    class _OneBadJob(_Crawler):
        def parse_details(self, ad, item, crawler_run_id):
            # crawler_run_id must be > 0, so this raises a ValidationError
            run_id = 0 if ad.external_id == "bad" else crawler_run_id
            return super().parse_details(ad, item, run_id)

    backend = _Backend()

    await crawl(_OneBadJob([ad("bad"), ad("good")]), backend)

    assert [job["external_id"] for job in backend.saved] == ["good"]


async def test_an_ad_that_cannot_be_opened_counts_as_failed():
    crawler = _Crawler([ad(str(i)) for i in range(4)], fail_ids={"0"})
    backend = _Backend()

    result = await crawl(crawler, backend)

    assert result.jobs_attempted == 4
    assert result.jobs_failed == 1
    assert [job["external_id"] for job in backend.saved] == ["1", "2", "3"]


async def test_every_opened_ad_failing_is_an_incomplete_crawl():
    crawler = _Crawler([ad("a"), ad("b")], fail_ids={"a", "b"})

    with pytest.raises(CrawlIncompleteError, match="all 2 jobs failed"):
        await crawl(crawler, _Backend())


# ---------- Chunks ----------


async def test_check_in_runs_in_chunks_while_discovery_is_still_running(monkeypatch):
    monkeypatch.setattr("crawlers.base_crawler.CHECKIN_CHUNK_SIZE", 2)
    events = []
    crawler = _Crawler([ad("a"), ad("b"), ad("c"), ad("d"), ad("e")], events=events)
    backend = _Backend(stored={"b", "d"}, events=events)

    result = await crawl(crawler, backend)

    assert events == [
        "session open",
        "listed a",
        "listed b",
        "check-in ['a', 'b']",
        "listed c",
        "listed d",
        "check-in ['c', 'd']",
        "listed e",
        "check-in ['e']",
        "session closed",
    ]
    assert crawler.opened == ["a", "c", "e"]
    assert result.ads_known == 2


async def test_an_id_the_backend_did_not_get_is_ignored():
    backend = _Backend(
        seen_answers=[ok_response({"known": 0, "unknown_ids": ["a", "zzz"]})]
    )
    crawler = _Crawler([ad("a")])

    await crawl(crawler, backend)

    assert crawler.opened == ["a"]


# ---------- FORCE_FULL_CRAWL ----------


async def test_force_full_crawl_skips_the_check_in_and_opens_every_ad(monkeypatch):
    monkeypatch.setattr("crawlers.base_crawler.FORCE_FULL_CRAWL", True)
    crawler = _Crawler([ad("a"), ad("b"), ad("a")])
    backend = _Backend(stored={"a", "b"})

    result = await crawl(crawler, backend)

    assert backend.check_ins == []
    assert crawler.opened == ["a", "b"]
    assert [job["external_id"] for job in backend.saved] == ["a", "b"]
    assert result.ads_listed == 2
    assert result.ads_known == 0


# ---------- Check-in failures ----------


@pytest.mark.parametrize(
    "first_failure",
    [
        error_response(503),
        error_response(500),
        error_response(429),
        error_response(408),
        httpx.ReadTimeout("timed out"),
        httpx.ConnectError("refused"),
        ThunderTokenError("no token"),
        ok_response({"known": 0}),  # no unknown_ids
        ok_response({"unknown_ids": [1, 2]}),  # not strings
        ok_response(["a"]),  # not an object
    ],
)
async def test_a_retryable_check_in_failure_is_retried(first_failure):
    backend = _Backend(
        seen_answers=[first_failure, ok_response({"known": 0, "unknown_ids": ["a"]})]
    )
    crawler = _Crawler([ad("a")])

    result = await crawl(crawler, backend)

    assert len(backend.check_ins) == 2
    assert crawler.opened == ["a"]
    assert result.ads_listed == 1


async def test_an_unreadable_json_body_is_retried():
    bad = ok_response(None)
    bad.json.side_effect = ValueError("not JSON")
    backend = _Backend(seen_answers=[bad, ok_response({"unknown_ids": []})])

    result = await crawl(_Crawler([ad("a")]), backend)

    assert len(backend.check_ins) == 2
    assert result.ads_known == 1


@pytest.mark.parametrize("status", [400, 401, 403, 404, 409, 422])
async def test_a_rejected_check_in_is_not_retried_and_the_crawl_is_incomplete(status):
    backend = _Backend(seen_answers=[error_response(status)])
    crawler = _Crawler([ad("a")])

    with pytest.raises(CrawlIncompleteError, match="check-in failed for 1 ads"):
        await crawl(crawler, backend)

    assert len(backend.check_ins) == 1
    # The chunk's ads are not opened: the crawl is not reconciled anyway, and
    # they are checked in again on the next run
    assert crawler.opened is None


async def test_a_check_in_that_keeps_failing_makes_the_crawl_incomplete():
    backend = _Backend(seen_answers=[error_response(503)] * MAX_RETRIES)
    crawler = _Crawler([ad("a")])

    with pytest.raises(CrawlIncompleteError, match="check-in failed for 1 ads"):
        await crawl(crawler, backend)

    assert len(backend.check_ins) == MAX_RETRIES


async def test_the_other_chunks_still_run_and_save_after_one_check_in_fails(
    monkeypatch,
):
    monkeypatch.setattr("crawlers.base_crawler.CHECKIN_CHUNK_SIZE", 1)
    backend = _Backend(
        seen_answers=[
            error_response(422),
            ok_response({"known": 0, "unknown_ids": ["b"]}),
        ]
    )
    crawler = _Crawler([ad("a"), ad("b")])

    with pytest.raises(CrawlIncompleteError):
        await crawl(crawler, backend)

    assert crawler.opened == ["b"]
    assert [job["external_id"] for job in backend.saved] == ["b"]


# ---------- Session ----------


async def test_the_session_is_closed_when_the_crawl_fails():
    class _BrokenDiscovery(_Crawler):
        async def discover(self):
            yield ad("a")
            raise RuntimeError("browser crashed")

    events = []
    crawler = _BrokenDiscovery([], events=events)

    with pytest.raises(RuntimeError, match="browser crashed"):
        await crawl(crawler, _Backend())

    assert events == ["session open", "session closed"]


async def test_the_default_session_does_nothing():
    class _NoSession(_Crawler):
        def session(self):
            return BaseJobCrawler.session(self)

    result = await crawl(_NoSession([ad("a")]), _Backend())

    assert result.usable_jobs == 1


async def test_a_crawler_without_discover_fails_clearly():
    class _Bare(BaseJobCrawler):
        SOURCE_NAME = SOURCE

    with pytest.raises(NotImplementedError, match="must implement discover"):
        await crawl(_Bare(), _Backend())


# ---------- Crawlers that open every ad ----------


def test_a_crawler_that_opens_every_ad_keeps_the_usable_jobs_rule():
    crawler = _Crawler([])

    with pytest.raises(CrawlIncompleteError, match="no usable jobs were fetched"):
        crawler._finish_crawl(usable_jobs=0)


def test_a_crawler_that_opens_every_ad_reports_no_listing_counts():
    result = _Crawler([])._finish_crawl(usable_jobs=3)

    assert result.ads_listed is None
    assert result.ads_known == 0
