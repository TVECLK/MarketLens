package models

import "time"

// SourceListing records that an ad on a source site (an ikman ad slug, a
// topjobs job number, ...) is already stored, as the job it was saved as or
// merged into. Several listings can point at one job. Rows are inserted by
// batch-save and deleted by reconciliation when their job closes.
type SourceListing struct {
	SourceID   uint      `json:"source_id"   gorm:"primaryKey;autoIncrement:false;not null"`
	Source     *Source   `json:"-"           gorm:"foreignKey:SourceID;constraint:OnDelete:CASCADE;"`
	ExternalID string    `json:"external_id" gorm:"primaryKey;type:text;not null"`
	JobPostID  uint      `json:"job_post_id" gorm:"not null;index:idx_source_listing_job_post_id"`
	JobPost    *JobPost  `json:"-"           gorm:"foreignKey:JobPostID;constraint:OnDelete:CASCADE;"`
	CreatedAt  time.Time `json:"created_at"`
}

func (SourceListing) TableName() string { return "source_listing" }
