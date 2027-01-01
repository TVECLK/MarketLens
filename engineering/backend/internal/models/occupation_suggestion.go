package models

import "time"

// OccupationSuggestion is a job role seen in a crawled ad that has no
// matching OccupationGroup yet. It is temporary: the row is deleted when an
// admin adds the role as an occupation group or rejects it, so there is no
// DeletedAt (GORM hard-deletes) and no status.
type OccupationSuggestion struct {
	ID        uint      `json:"id"         gorm:"primaryKey"`
	Name      string    `json:"name"       gorm:"size:255;not null"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (OccupationSuggestion) TableName() string { return "occupation_suggestion" }
