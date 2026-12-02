package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"marketlens-go-backend/internal/ingestion"
)

// jobsOf builds one job per employer given, with ids j00, j01, ... in order.
// Every job has a different role, so none repeats another.
func jobsOf(employers ...string) []ingestion.RawJobInput {
	jobs := make([]ingestion.RawJobInput, len(employers))
	for i, e := range employers {
		jobs[i] = ingestion.RawJobInput{
			JobID:       fmt.Sprintf("j%02d", i),
			Employer:    e,
			JobRole:     fmt.Sprintf("role %d", i),
			Location:    "Colombo",
			Description: fmt.Sprintf("description %d", i),
		}
	}
	return jobs
}

// employersN returns count employer names: emp0, emp1, ...
func employersN(count int) []string {
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprintf("emp%d", i)
	}
	return names
}

// repeat returns name count times.
func repeat(name string, count int) []string {
	names := make([]string, count)
	for i := range names {
		names[i] = name
	}
	return names
}

func jobIDs(jobs []ingestion.RawJobInput) []string {
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.JobID
	}
	return ids
}

func TestSplitIntoGroups(t *testing.T) {
	tests := []struct {
		name       string
		employers  []string
		workers    int
		wantGroups int
		wantSize   int // size every group must have; 0 means not checked
	}{
		{"jobs spread over the workers", employersN(20), 4, 4, 5},
		{"employers are balanced by job count", append(append(repeat("a", 3), repeat("b", 3)...), append(repeat("c", 3), repeat("d", 3)...)...), 4, 4, 3},
		{"fewer employers than workers", []string{"a", "b", "a"}, 4, 2, 0},
		{"one employer is one group", repeat("a", 5), 4, 1, 5},
		{"one worker is one group", employersN(6), 1, 1, 6},
		{"spelling and case of an employer are ignored", []string{"Nawaloka", "Softlogic", "  nawaloka ", "NAWALOKA", "Softlogic"}, 3, 2, 0},
		{"no jobs", nil, 4, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobs := jobsOf(tt.employers...)
			groups := splitIntoGroups(jobs, tt.workers)

			if len(groups) != tt.wantGroups {
				t.Fatalf("groups = %d, want %d", len(groups), tt.wantGroups)
			}

			total := 0
			home := map[string]int{}
			for gi, g := range groups {
				total += len(g)
				if tt.wantSize > 0 && len(g) != tt.wantSize {
					t.Errorf("group %d has %d jobs, want %d", gi, len(g), tt.wantSize)
				}
				for _, j := range g {
					key := normalizeText(j.Employer)
					if prev, ok := home[key]; ok && prev != gi {
						t.Errorf("employer %q is split across groups %d and %d", key, prev, gi)
					}
					home[key] = gi
				}
			}
			if total != len(jobs) {
				t.Errorf("groups hold %d jobs, want %d", total, len(jobs))
			}
		})
	}
}

func TestDropRepeatedJobs(t *testing.T) {
	ad := func(id, employer, role, location, description string) ingestion.RawJobInput {
		return ingestion.RawJobInput{JobID: id, Employer: employer, JobRole: role, Location: location, Description: description}
	}

	tests := []struct {
		name string
		jobs []ingestion.RawJobInput
		want []string
	}{
		{
			"same ad differing in case and spacing is dropped",
			[]ingestion.RawJobInput{
				ad("1", "Nawaloka", "Nurse", "Colombo", "Ward duty"),
				ad("2", " nawaloka", "NURSE", "Colombo", "WARD   duty"),
			},
			[]string{"1"},
		},
		{
			"different location is a different ad",
			[]ingestion.RawJobInput{
				ad("1", "Nawaloka", "Nurse", "Colombo", "Ward duty"),
				ad("2", "Nawaloka", "Nurse", "Kandy", "Ward duty"),
			},
			[]string{"1", "2"},
		},
		{
			"first copy is kept and order is preserved",
			[]ingestion.RawJobInput{
				ad("1", "A", "x", "c", "d"),
				ad("2", "B", "y", "c", "d"),
				ad("3", "A", "x", "c", "d"),
			},
			[]string{"1", "2"},
		},
		{"no jobs", nil, []string{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := jobIDs(dropRepeatedJobs(tt.jobs))
			if !slices.Equal(got, tt.want) {
				t.Errorf("kept %v, want %v", got, tt.want)
			}
		})
	}
}

// recordingProcessor records every group it is given, fails the jobs in
// failIDs with a transient error, and tracks how many calls ran at once.
type recordingProcessor struct {
	mu      sync.Mutex
	groups  [][]string
	failIDs map[string]bool
	hold    time.Duration
	running atomic.Int32
	peak    atomic.Int32
}

func (p *recordingProcessor) ProcessBatch(_ context.Context, jobs []ingestion.RawJobInput) []ingestion.FailedJob {
	n := p.running.Add(1)
	for {
		old := p.peak.Load()
		if n <= old || p.peak.CompareAndSwap(old, n) {
			break
		}
	}
	time.Sleep(p.hold)
	p.running.Add(-1)

	p.mu.Lock()
	defer p.mu.Unlock()
	p.groups = append(p.groups, jobIDs(jobs))
	var failed []ingestion.FailedJob
	for _, j := range jobs {
		if p.failIDs[j.JobID] {
			failed = append(failed, ingestion.FailedJob{JobID: j.JobID, StatusCode: http.StatusServiceUnavailable, Error: "busy"})
		}
	}
	return failed
}

func TestConcurrentProcessor(t *testing.T) {
	repeated := append(jobsOf("a", "b"), jobsOf("a")...)
	repeated[2].JobID = "copy"
	repeated[2].JobRole, repeated[2].Description = repeated[0].JobRole, repeated[0].Description

	tests := []struct {
		name         string
		jobs         []ingestion.RawJobInput
		workers      int
		hold         time.Duration
		failIDs      map[string]bool
		wantCalls    int
		wantOverlap  bool // some calls must have run at the same time
		wantFailures []string
		wantNotSent  []string // jobs that must never reach the processor
	}{
		{
			name:        "groups run at the same time",
			jobs:        jobsOf(employersN(12)...),
			workers:     4,
			hold:        50 * time.Millisecond,
			wantCalls:   4,
			wantOverlap: true,
		},
		{
			name:         "failures come back in batch order",
			jobs:         jobsOf(employersN(12)...),
			workers:      4,
			failIDs:      map[string]bool{"j09": true, "j01": true, "j05": true},
			wantCalls:    4,
			wantFailures: []string{"j01", "j05", "j09"},
		},
		{
			name:      "one worker is a single call",
			jobs:      jobsOf(employersN(12)...),
			workers:   1,
			wantCalls: 1,
		},
		{
			name:      "one employer is a single call",
			jobs:      jobsOf(repeat("a", 12)...),
			workers:   4,
			wantCalls: 1,
		},
		{
			name:        "a repeated ad is never sent",
			jobs:        repeated,
			workers:     4,
			wantCalls:   2, // employers a and b remain, one group each
			wantNotSent: []string{"copy"},
		},
		{
			name:      "no jobs make no call",
			jobs:      nil,
			workers:   4,
			wantCalls: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingProcessor{hold: tt.hold, failIDs: tt.failIDs}
			got := newConcurrentProcessor(rec, tt.workers).ProcessBatch(context.Background(), tt.jobs)

			if len(rec.groups) != tt.wantCalls {
				t.Errorf("calls = %d, want %d", len(rec.groups), tt.wantCalls)
			}
			if tt.wantOverlap && rec.peak.Load() < 2 {
				t.Errorf("peak concurrency = %d, want calls to overlap", rec.peak.Load())
			}

			var sent []string
			for _, g := range rec.groups {
				sent = append(sent, g...)
			}
			slices.Sort(sent)
			if len(slices.Compact(slices.Clone(sent))) != len(sent) {
				t.Errorf("a job was sent more than once: %v", sent)
			}
			for _, id := range tt.wantNotSent {
				if slices.Contains(sent, id) {
					t.Errorf("job %q was sent but should have been dropped", id)
				}
			}
			if tt.wantNotSent == nil && len(sent) != len(tt.jobs) {
				t.Errorf("sent %d jobs, want %d", len(sent), len(tt.jobs))
			}

			var gotFailures []string
			for _, f := range got {
				gotFailures = append(gotFailures, f.JobID)
			}
			if !slices.Equal(gotFailures, tt.wantFailures) {
				t.Errorf("failures = %v, want %v", gotFailures, tt.wantFailures)
			}
		})
	}
}
