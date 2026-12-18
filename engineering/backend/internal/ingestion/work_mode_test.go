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
		name    string
		scope   string
		country string
		want    models.JobScope
	}{
		{"local", "local", "Sri Lanka", models.JobScopeLocal},
		{"foreign", "foreign", "United Arab Emirates", models.JobScopeForeign},
		{"trims and lower-cases foreign", " Foreign ", "", models.JobScopeForeign},
		{"lower-cases local", "LOCAL", "", models.JobScopeLocal},
		{"a valid scope wins over the country", "local", "United Arab Emirates", models.JobScopeLocal},
		{"invalid scope, foreign country", "overseas", "United Arab Emirates", models.JobScopeForeign},
		{"empty scope, foreign country", "", "Qatar", models.JobScopeForeign},
		{"empty scope, foreign country with spaces", "", "  Qatar ", models.JobScopeForeign},
		{"invalid scope, Sri Lanka", "overseas", "Sri Lanka", models.JobScopeLocal},
		{"invalid scope, Sri Lanka in other casing", "overseas", "sri lanka", models.JobScopeLocal},
		{"invalid scope, Not specified", "overseas", models.CountryNotSpecified, models.JobScopeLocal},
		{"invalid scope, Not specified in other casing", "", "NOT SPECIFIED", models.JobScopeLocal},
		{"invalid scope, empty country", "overseas", "", models.JobScopeLocal},
		{"empty scope, empty country", "", "", models.JobScopeLocal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeJobScope(tt.scope, tt.country); got != tt.want {
				t.Errorf("normalizeJobScope(%q, %q) = %q, want %q", tt.scope, tt.country, got, tt.want)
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
