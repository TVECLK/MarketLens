package mcpserver

import (
	"context"
	"strings"
	"sync"

	"marketlens-go-backend/internal/ingestion"
)

// manualUploadConcurrency is how many groups of a newspaper submission are
// processed at the same time. Each job costs several LLM calls, so more
// workers cut the wait but also make LLM rate limits more likely.
const manualUploadConcurrency = 4

// concurrentProcessor runs the real batch processor on several groups of a
// batch at the same time, so a long submission does not outlast the client's
// timeout. The ingestion service itself stays sequential and untouched.
type concurrentProcessor struct {
	inner   batchProcessor
	workers int
}

func newConcurrentProcessor(inner batchProcessor, workers int) concurrentProcessor {
	return concurrentProcessor{inner: inner, workers: max(workers, 1)}
}

// ProcessBatch implements batchProcessor. Failures are returned in the order
// of the jobs they belong to.
func (p concurrentProcessor) ProcessBatch(ctx context.Context, jobs []ingestion.RawJobInput) []ingestion.FailedJob {
	groups := splitIntoGroups(dropRepeatedJobs(jobs), p.workers)
	if len(groups) <= 1 {
		if len(groups) == 0 {
			return nil
		}
		return p.inner.ProcessBatch(ctx, groups[0])
	}

	results := make([][]ingestion.FailedJob, len(groups))
	var wg sync.WaitGroup
	for i, g := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = p.inner.ProcessBatch(ctx, g)
		}()
	}
	wg.Wait()

	position := make(map[string]int, len(jobs))
	for i, j := range jobs {
		position[j.JobID] = i
	}
	var failures []ingestion.FailedJob
	for _, r := range results {
		failures = append(failures, r...)
	}
	sortFailures(failures, position)
	return failures
}

// sortFailures orders failures by the position of their job in the batch.
func sortFailures(failures []ingestion.FailedJob, position map[string]int) {
	// Insertion sort: failures are few, and it is stable.
	for i := 1; i < len(failures); i++ {
		for j := i; j > 0 && position[failures[j].JobID] < position[failures[j-1].JobID]; j-- {
			failures[j], failures[j-1] = failures[j-1], failures[j]
		}
	}
}

// normalizeText lower-cases s and collapses runs of whitespace, so two
// readings of the same ad that differ only in spacing or case compare equal.
func normalizeText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// dropRepeatedJobs removes a job whose employer, role, location and
// description are the same, apart from case and spacing, as an earlier job in
// the list. The first copy is kept.
func dropRepeatedJobs(jobs []ingestion.RawJobInput) []ingestion.RawJobInput {
	seen := make(map[string]struct{}, len(jobs))
	kept := make([]ingestion.RawJobInput, 0, len(jobs))
	for _, j := range jobs {
		key := strings.Join([]string{
			normalizeText(j.Employer), normalizeText(j.JobRole),
			normalizeText(j.Location), normalizeText(j.Description),
		}, "\x00")
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		kept = append(kept, j)
	}
	return kept
}

// splitIntoGroups divides jobs into at most n groups of similar size
func splitIntoGroups(jobs []ingestion.RawJobInput, n int) [][]ingestion.RawJobInput {
	if len(jobs) == 0 {
		return nil
	}

	var order []string
	byEmployer := make(map[string][]ingestion.RawJobInput)
	for _, j := range jobs {
		key := normalizeText(j.Employer)
		if _, ok := byEmployer[key]; !ok {
			order = append(order, key)
		}
		byEmployer[key] = append(byEmployer[key], j)
	}

	// Largest employers first, ties by first appearance, so the sizes balance.
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && len(byEmployer[order[j]]) > len(byEmployer[order[j-1]]); j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}

	groups := make([][]ingestion.RawJobInput, min(n, len(order)))
	for _, key := range order {
		smallest := 0
		for i := range groups {
			if len(groups[i]) < len(groups[smallest]) {
				smallest = i
			}
		}
		groups[smallest] = append(groups[smallest], byEmployer[key]...)
	}
	return groups
}
