import pytest

from parsers import RoosterParser
from parsers.rooster_parser import rooster_job_id


@pytest.mark.parametrize(
    "job, external_id",
    [
        ({"id": 520240}, "520240"),
        ({"id": " 520240 "}, "520240"),
        ({}, None),
        ({"id": None}, None),
        ({"id": ""}, None),
        ({"id": True}, None),
        ({"id": 1.5}, None),
    ],
)
def test_rooster_job_id(job, external_id):
    assert rooster_job_id(job) == external_id


def test_the_parsed_job_carries_the_rooster_id():
    job = RoosterParser("rooster").parse_rule_based_fields(
        {"id": 7, "title": "Engineer", "description": "Builds things"}, 3
    )

    assert job.external_id == "7"
    assert job.job_role == "Engineer"
    assert job.crawler_run_id == 3
