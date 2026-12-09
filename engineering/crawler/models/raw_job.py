import uuid
from typing import Optional

from pydantic import BaseModel, Field


class RawJobInput(BaseModel):
    job_id: str = Field(default_factory=lambda: str(uuid.uuid4()))
    employer: str = Field(default="")
    job_role: str = Field(default="")
    location: str = Field(default="")
    description: str = Field(default="")
    crawler_run_id: int = Field(gt=0)
    source: str = Field(pattern=r"\S")
    # The ad's id on the source site (an ikman ad slug, a topjobs job number,
    # ...). With it, the backend records the ad as stored, and later runs skip
    # opening it again. None for a crawler that does not send it yet; the
    # backend then saves the job as before.
    external_id: Optional[str] = Field(default=None, max_length=255)
