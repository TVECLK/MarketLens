from typing import Optional

from .base_parser import BaseJobParser
from models import RawJobInput


def rooster_job_id(job: dict) -> Optional[str]:
    """The job's id on rooster (the search API's integer `id`), as text. None if
    it has none, so the job is saved without an external id, as before."""
    job_id = job.get("id")
    # bool is an int in Python, but never a real id
    if isinstance(job_id, int) and not isinstance(job_id, bool):
        return str(job_id)
    if isinstance(job_id, str) and job_id.strip():
        return job_id.strip()
    return None


class RoosterParser(BaseJobParser):
    def parse_rule_based_fields(self, job: dict, crawler_run_id: int) -> RawJobInput:
        return RawJobInput(
            employer=job.get("company_name") or "",
            job_role=job.get("title") or "",
            location=job.get("location") or "",
            description=job.get("description") or "",
            crawler_run_id=crawler_run_id,
            source=self._source_name,
            # The search results already hold the full job, so rooster is not
            # crawled incrementally. The id still lets batch-save stamp a job it
            # already has (its fast path) instead of running the similarity check
            external_id=rooster_job_id(job),
        )
