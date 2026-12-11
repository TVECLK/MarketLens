CREATE TABLE IF NOT EXISTS employer (
    id          BIGSERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS job_type (
    id          SERIAL PRIMARY KEY,
    type        VARCHAR(50) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS skills (
    id          SERIAL PRIMARY KEY,
    skill       VARCHAR(100) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS ai_version (
    id          SERIAL PRIMARY KEY,
    version     VARCHAR(50) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS education_level (
    id          SERIAL PRIMARY KEY,
    level       VARCHAR(100) NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS geo_data (
    id          BIGSERIAL PRIMARY KEY,
    longitude   DECIMAL(9,6) NOT NULL,
    latitude    DECIMAL(9,6) NOT NULL,
    province    VARCHAR(100) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

-- auto:   collected by a crawler; name matches the crawler parser's `source=` value
-- manual: entered by hand (e.g. newspaper ads via manual upload)
DO $$
BEGIN
    CREATE TYPE source_type_enum AS ENUM ('auto', 'manual');
EXCEPTION
    WHEN duplicate_object THEN NULL;
END
$$;

CREATE TABLE IF NOT EXISTS source (
    id          SERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL UNIQUE,
    type        source_type_enum NOT NULL,
    is_active   BOOLEAN NOT NULL DEFAULT TRUE,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS crawler_runs (
    id               BIGSERIAL PRIMARY KEY,
    started_at       TIMESTAMPTZ,
    finished_at      TIMESTAMPTZ,
    status           VARCHAR(50) NOT NULL,
    -- CRAWLER for web crawler runs, MANUAL_UPLOAD for newspaper upload sessions.
    kind             VARCHAR(20) NOT NULL DEFAULT 'CRAWLER',
    -- Set for MANUAL_UPLOAD only: the source the session uploads for.
    source_id        INT REFERENCES source(id),
    -- Token subject of the uploader; 'crawler' for web crawler runs.
    created_by       VARCHAR(255) NOT NULL DEFAULT 'crawler',
    -- Last time an upload session saved a batch; an idle session expires.
    last_activity_at TIMESTAMPTZ,
    created_at       TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at       TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT chk_manual_upload_has_source CHECK (kind <> 'MANUAL_UPLOAD' OR source_id IS NOT NULL)
);

-- The database guarantees one running upload session per newspaper source.
CREATE UNIQUE INDEX IF NOT EXISTS uniq_running_manual_session_per_source
    ON crawler_runs (source_id)
    WHERE status = 'RUNNING' AND kind = 'MANUAL_UPLOAD';

CREATE TABLE IF NOT EXISTS experience (
    id          SERIAL PRIMARY KEY,
    name        VARCHAR(100) NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS formality (
    id              SERIAL PRIMARY KEY,
    formality_type  VARCHAR(50) NOT NULL UNIQUE,
    created_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at      TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS gender (
    id          SERIAL PRIMARY KEY,
    gender_type VARCHAR(50) NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS vocational_education (
    id          SERIAL PRIMARY KEY,
    level       VARCHAR(100) NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS employment_sector (
    id          SERIAL PRIMARY KEY,
    sector      VARCHAR(100) NOT NULL UNIQUE,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

-- -----------------------------------------------------------------------------
-- Occupation hierarchy (major -> sub-major -> minor -> unit -> occupation)
-- -----------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS major_group (
    id          SERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL,
    code        VARCHAR(50) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS sub_major_group (
    id              SERIAL PRIMARY KEY,
    major_group_id  INT NOT NULL REFERENCES major_group(id) ON DELETE CASCADE,
    name            VARCHAR(255) NOT NULL,
    code            VARCHAR(50) NOT NULL,
    created_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at      TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS minor_group (
    id                  SERIAL PRIMARY KEY,
    sub_major_group_id  INT NOT NULL REFERENCES sub_major_group(id) ON DELETE CASCADE,
    name                VARCHAR(255) NOT NULL,
    code                VARCHAR(50) NOT NULL,
    created_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at          TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS unit_group (
    id              SERIAL PRIMARY KEY,
    minor_group_id  INT NOT NULL REFERENCES minor_group(id) ON DELETE CASCADE,
    name            VARCHAR(255) NOT NULL,
    code            VARCHAR(50) NOT NULL,
    created_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at      TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS occupation_group (
    id              SERIAL PRIMARY KEY,
    unit_group_id   INT NOT NULL REFERENCES unit_group(id) ON DELETE CASCADE,
    name            VARCHAR(255) NOT NULL,
    code            VARCHAR(50) NOT NULL,
    created_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at      TIMESTAMPTZ
);

-- -----------------------------------------------------------------------------
-- Industry hierarchy (sector -> division -> group -> class -> subclass)
-- -----------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS industry_sector (
    id          SERIAL PRIMARY KEY,
    name        VARCHAR(255) NOT NULL,
    code        VARCHAR(50) NOT NULL,
    created_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at  TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at  TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS industry_division (
    id                  SERIAL PRIMARY KEY,
    industry_sector_id  INT NOT NULL REFERENCES industry_sector(id) ON DELETE CASCADE,
    name                VARCHAR(255) NOT NULL,
    code                VARCHAR(50) NOT NULL,
    created_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at          TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS industry_group (
    id                      SERIAL PRIMARY KEY,
    industry_division_id    INT NOT NULL REFERENCES industry_division(id) ON DELETE CASCADE,
    name                    VARCHAR(255) NOT NULL,
    code                    VARCHAR(50) NOT NULL,
    created_at              TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at              TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at              TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS industry_class (
    id                  SERIAL PRIMARY KEY,
    industry_group_id   INT NOT NULL REFERENCES industry_group(id) ON DELETE CASCADE,
    name                VARCHAR(255) NOT NULL,
    code                VARCHAR(50) NOT NULL,
    created_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at          TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS industry_subclass (
    id                  SERIAL PRIMARY KEY,
    industry_class_id   INT NOT NULL REFERENCES industry_class(id) ON DELETE CASCADE,
    name                VARCHAR(500) NOT NULL,
    code                VARCHAR(50) NOT NULL,
    created_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at          TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    deleted_at          TIMESTAMPTZ
);

-- -----------------------------------------------------------------------------
-- Core job post tables
-- -----------------------------------------------------------------------------
DO $$
BEGIN
    CREATE TYPE work_mode_enum AS ENUM ('remote', 'onsite', 'hybrid');
EXCEPTION
    WHEN duplicate_object THEN NULL;
END
$$;

CREATE TABLE IF NOT EXISTS job_post (
    id              BIGSERIAL PRIMARY KEY,
    employer_id     BIGINT REFERENCES employer(id),
    job_type_id     INT REFERENCES job_type(id),
    job_role        VARCHAR(255) NOT NULL,
    work_mode       work_mode_enum NOT NULL DEFAULT 'onsite',
    job_description TEXT,
    location        VARCHAR(255),
    no_of_vacancies INT NOT NULL DEFAULT 1,
    created_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS job_post_skills (
    job_post_id BIGINT REFERENCES job_post(id) ON DELETE CASCADE,
    skill_id    INT    REFERENCES skills(id)   ON DELETE CASCADE,
    PRIMARY KEY (job_post_id, skill_id)
);

CREATE TABLE IF NOT EXISTS meta_data (
    id                      BIGSERIAL PRIMARY KEY,
    job_post_id             BIGINT UNIQUE REFERENCES job_post(id) ON DELETE CASCADE,

    -- classification / enrichment lookups (all nullable, ON DELETE SET NULL)
    ai_version_id           INT    REFERENCES ai_version(id)           ON DELETE SET NULL,
    education_level_id      INT    REFERENCES education_level(id)      ON DELETE SET NULL,
    crawler_run_id          BIGINT REFERENCES crawler_runs(id)         ON DELETE SET NULL,
    geo_data_id             BIGINT REFERENCES geo_data(id)             ON DELETE SET NULL,
    source_id               INT    REFERENCES source(id)               ON DELETE SET NULL,
    experience_id           INT    REFERENCES experience(id)           ON DELETE SET NULL,
    occupation_group_id     INT    REFERENCES occupation_group(id)     ON DELETE SET NULL,
    industry_subclass_id    INT    REFERENCES industry_subclass(id)    ON DELETE SET NULL,
    formality_id            INT    REFERENCES formality(id)            ON DELETE SET NULL,
    gender_id               INT    REFERENCES gender(id)               ON DELETE SET NULL,
    vocational_education_id INT    REFERENCES vocational_education(id) ON DELETE SET NULL,
    employment_sector_id    INT    REFERENCES employment_sector(id)    ON DELETE SET NULL,

    posted_at               TIMESTAMPTZ NOT NULL,
    end_date                TIMESTAMPTZ,
    minhash_signature       INTEGER[],
    confidence_score        DECIMAL(5,4) NOT NULL,

    created_at              TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP,
    updated_at              TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP
);

-- -----------------------------------------------------------------------------
-- Deduplication (LSH) index table
-- -----------------------------------------------------------------------------

CREATE TABLE IF NOT EXISTS lsh_index (
    bucket_key  VARCHAR(64) NOT NULL,
    band_no     INT NOT NULL,
    job_post_id BIGINT NOT NULL REFERENCES job_post(id) ON DELETE CASCADE,
    PRIMARY KEY (bucket_key, job_post_id)
);

-- -----------------------------------------------------------------------------
-- Indexes
-- -----------------------------------------------------------------------------

CREATE INDEX IF NOT EXISTS idx_lsh_index_job_post_id
    ON lsh_index (job_post_id);

CREATE INDEX IF NOT EXISTS idx_job_post_skills_skill_id
    ON job_post_skills (skill_id);

CREATE INDEX IF NOT EXISTS idx_metadata_snapshot_reconcile
    ON meta_data (crawler_run_id, end_date)
    WHERE end_date IS NULL;

CREATE INDEX IF NOT EXISTS idx_metadata_posted_at ON meta_data (posted_at);
CREATE INDEX IF NOT EXISTS idx_metadata_occgroup_posted_at ON meta_data (occupation_group_id, posted_at);
CREATE INDEX IF NOT EXISTS idx_metadata_indsubclass_posted_at ON meta_data (industry_subclass_id, posted_at);
-- -----------------------------------------------------------------------------
-- Yearly summaries
--
-- When a calendar year falls out of the raw-data window (the last 3 years),
-- the retention job copies its totals here and then deletes its raw job
-- rows. See cmd/retention and internal/service/retention.go.
--
-- stats_year_occupation / stats_year_industry hold one row per
-- (root, dimension, year, value). root_id is a major_group / industry_sector.
-- value_id means a different thing per dimension, so it is not a foreign key:
--   total                 0
--   gender                gender.id
--   education_level       education_level.id
--   experience            experience.id
--   formality             formality.id
--   vocational_education  vocational_education.id
--   employment_sector     employment_sector.id
--   province              geo_data.id
--   job_type              job_type.id
--   work_mode             code from models.WorkModeCodes (1 remote, 2 onsite,
--                         3 hybrid): work_mode_enum is an enum, not a table
-- A job with no value for a dimension is stored with value_id 0, so every
-- dimension of a root adds up to its 'total'.
--
-- year_status_enum is the status of a year in stats_year_total:
--   rolled_up  summary written and checked against the raw rows; none deleted yet
--   purging    deletes have started, so raw rows may be partly gone; the summary is
--              final and must never be recalculated from the remaining rows
--   purged     all raw rows of the year are deleted
-- -----------------------------------------------------------------------------

DO $$
BEGIN
    CREATE TYPE year_status_enum AS ENUM ('rolled_up', 'purging', 'purged');
EXCEPTION
    WHEN duplicate_object THEN NULL;
END
$$;

CREATE TABLE IF NOT EXISTS stats_year_total (
    year          INT PRIMARY KEY,
    vacancy_count BIGINT NOT NULL,       -- every vacancy posted that year, classified or not
    status        year_status_enum NOT NULL,
    rolled_up_at  TIMESTAMPTZ NOT NULL,
    purged_at     TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS stats_year_occupation (
    root_id       INT NOT NULL REFERENCES major_group(id),
    dimension     VARCHAR(30) NOT NULL,
    year          INT NOT NULL REFERENCES stats_year_total(year),
    value_id      INT NOT NULL,
    vacancy_count BIGINT NOT NULL,
    PRIMARY KEY (root_id, dimension, year, value_id)
);

CREATE TABLE IF NOT EXISTS stats_year_industry (
    root_id       INT NOT NULL REFERENCES industry_sector(id),
    dimension     VARCHAR(30) NOT NULL,
    year          INT NOT NULL REFERENCES stats_year_total(year),
    value_id      INT NOT NULL,
    vacancy_count BIGINT NOT NULL,
    PRIMARY KEY (root_id, dimension, year, value_id)
);
