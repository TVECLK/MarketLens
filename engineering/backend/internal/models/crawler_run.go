package models

import "time"

// Kinds of crawler run. A web crawler run is CRAWLER. A newspaper upload
// session is MANUAL_UPLOAD: it belongs to one source and one user, and it never
// ends or is ended by any other run.
const (
	CrawlerRunKindCrawler      = "CRAWLER"
	CrawlerRunKindManualUpload = "MANUAL_UPLOAD"
)

// CreatedByCrawler is the created_by of runs started by a web crawler. Upload
// sessions carry the subject of the user's token instead.
const CreatedByCrawler = "crawler"

// Crawler run

type CrawlerRun struct {
	ID         uint       `json:"id"          gorm:"primaryKey"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Status     string     `json:"status"      gorm:"size:50"`
	// Kind is CRAWLER or MANUAL_UPLOAD. An upload session must have a source.
	Kind string `json:"kind" gorm:"size:20;not null;default:CRAWLER;check:chk_manual_upload_has_source,kind <> 'MANUAL_UPLOAD' OR source_id IS NOT NULL"`
	// SourceID is set for upload sessions only. At most one running upload
	// session may exist per source.
	SourceID *uint `json:"source_id" gorm:"uniqueIndex:uniq_running_manual_session_per_source,where:status = 'RUNNING' AND kind = 'MANUAL_UPLOAD'"`
	// CreatedBy is the token subject of the uploader, or "crawler".
	CreatedBy string `json:"created_by" gorm:"size:255;not null;default:crawler"`
	// LastActivityAt is when an upload session last saved a batch; an idle
	// session expires.
	LastActivityAt *time.Time `json:"last_activity_at"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func (CrawlerRun) TableName() string { return "crawler_runs" }
