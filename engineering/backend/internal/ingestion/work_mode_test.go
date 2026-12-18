package ingestion

import (
	"testing"

	"marketlens-go-backend/internal/models"
)

func TestNormalizeWorkMode(t *testing.T) {
	tests := []struct {
		in   string
		want models.WorkMode
	}{
		{"remote", models.WorkModeRemote},
		{"Remote", models.WorkModeRemote},
		{" HYBRID ", models.WorkModeHybrid},
		{"onsite", models.WorkModeOnsite},
		{"on-site", models.WorkModeOnsite},
		{"", models.WorkModeOnsite},
		{"work from home", models.WorkModeOnsite},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := normalizeWorkMode(tt.in); got != tt.want {
				t.Errorf("normalizeWorkMode(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeJobScope(t *testing.T) {
	tests := []struct {
		in   string
		want models.JobScope
	}{
		{"local", models.JobScopeLocal},
		{"foreign", models.JobScopeForeign},
		{" Foreign ", models.JobScopeForeign},
		{"LOCAL", models.JobScopeLocal},
		{"overseas", models.JobScopeLocal},
		{"", models.JobScopeLocal},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := normalizeJobScope(tt.in); got != tt.want {
				t.Errorf("normalizeJobScope(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeCountry(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Sri Lanka", "Sri Lanka"},
		{"  United Arab Emirates ", "United Arab Emirates"},
		{"", models.CountryNotSpecified},
		{"   ", models.CountryNotSpecified},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			if got := normalizeCountry(tt.in); got != tt.want {
				t.Errorf("normalizeCountry(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}
