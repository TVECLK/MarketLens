package ingestion

import (
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"marketlens-go-backend/internal/service"

	"github.com/lib/pq"
)

const shingleSize = 3

const maxHash32 = ^uint32(0)

// JobData is the text fields a MinHash signature is built from.
type JobData struct {
	Employer    string
	JobRole     string
	Location    string
	Description string
}

// LSHIndex is one LSH band's bucket key.
type LSHIndex struct {
	BandNo    int
	BucketKey string
}

// ErrTooLittleText means a job's normalized text is shorter than one
// shingle, so it has no MinHash signature to compare.
var ErrTooLittleText = errors.New("too little text to fingerprint")

// normalizeText joins a job's text fields, lowercases them and collapses
// runs of whitespace: the text a signature is built from, and the text
// whose length decides whether there is enough to fingerprint.
func normalizeText(job JobData) string {
	text := strings.ToLower(strings.Join([]string{
		job.Employer, job.JobRole, job.Location, job.Description,
	}, " "))
	return strings.Join(strings.Fields(text), " ")
}

// hasUsableText reports whether a job's normalized text is at least one
// shingle long. Shorter text (including none at all) gives no shingles, so
// every such job would get the same all-max signature and match the first
// one as a duplicate.
func hasUsableText(job JobData) bool {
	return utf8.RuneCountInString(normalizeText(job)) >= shingleSize
}

// GenerateMinHashAndLSH computes the MinHash signature and LSH bucket
// keys for a job. It returns ErrTooLittleText when the job has no usable
// text, so no caller can get a signature that matches every other short job.
func GenerateMinHashAndLSH(job JobData, numPerm, numBands int) ([]uint32, []LSHIndex, error) {
	text := normalizeText(job)
	if utf8.RuneCountInString(text) < shingleSize {
		return nil, nil, ErrTooLittleText
	}

	shingles := shingle(text, shingleSize)

	sig := slices.Repeat([]uint32{maxHash32}, numPerm)

	for s := range shingles {
		b := []byte(s)
		for i := 0; i < numPerm; i++ {
			h := seededHash32(uint32(i), b)
			if h < sig[i] {
				sig[i] = h
			}
		}
	}

	hashesPerBand := numPerm / numBands
	lshIndexes := make([]LSHIndex, 0, numBands)
	for band := 0; band < numBands; band++ {
		start := band * hashesPerBand
		end := start + hashesPerBand
		bandHashes := sig[start:end]

		buf := make([]byte, 4*len(bandHashes))
		for i, h := range bandHashes {
			binary.LittleEndian.PutUint32(buf[i*4:], h)
		}
		sum := md5.Sum(buf)
		bucketKey := "b" + strconv.Itoa(band) + "_" + hex.EncodeToString(sum[:])[:16]

		lshIndexes = append(lshIndexes, LSHIndex{BandNo: band, BucketKey: bucketKey})
	}

	return sig, lshIndexes, nil
}

// seededHash32 gives MinHash num_perm independent hash functions by
// mixing the permutation index into an FNV-1a hash alongside the
// shingle bytes.
func seededHash32(seed uint32, shingleBytes []byte) uint32 {
	var seedBuf [4]byte
	binary.LittleEndian.PutUint32(seedBuf[:], seed)

	h := fnv.New32a()
	h.Write(seedBuf[:])
	h.Write(shingleBytes)

	return h.Sum32()
}

// shingle returns unique k-length shingles, indexed by unicode code
// point (rune) to match Python 3's str slicing semantics.
func shingle(text string, k int) map[string]struct{} {
	runes := []rune(text)
	set := make(map[string]struct{})
	for i := 0; i+k <= len(runes); i++ {
		set[string(runes[i:i+k])] = struct{}{}
	}
	return set
}

// locationsCompatible: exact match, then substring, then stopword-
// filtered word overlap.
func locationsCompatible(locA, locB string) bool {
	if locA == "" || locB == "" {
		return true
	}
	if locA == locB {
		return true
	}
	if strings.Contains(locB, locA) || strings.Contains(locA, locB) {
		return true
	}

	stopwords := map[string]struct{}{
		"the": {}, "of": {}, "in": {}, "at": {}, "and": {}, "a": {},
		"sri": {}, "lanka": {}, "district": {}, "province": {},
	}
	wordsA := wordSet(locA, stopwords)
	wordsB := wordSet(locB, stopwords)
	for w := range wordsA {
		if _, ok := wordsB[w]; ok {
			return true
		}
	}
	return false
}

func wordSet(s string, stop map[string]struct{}) map[string]struct{} {
	out := make(map[string]struct{})
	for _, w := range strings.Fields(s) {
		if _, isStop := stop[w]; !isStop {
			out[w] = struct{}{}
		}
	}
	return out
}

// ToPQArray converts a []uint32 signature into a pq.Int64Array
func ToPQArray(sig []uint32) pq.Int64Array {
	out := make(pq.Int64Array, len(sig))
	for i, v := range sig {
		out[i] = int64(int32(v))
	}
	return out
}

// FromPQArray reverses ToPQArray.
func FromPQArray(arr pq.Int64Array) []uint32 {
	out := make([]uint32, len(arr))
	for i, v := range arr {
		out[i] = uint32(int32(v))
	}
	return out
}

// CheckDuplicate looks up candidate jobs sharing any of the given LSH
// bucket keys and returns whether the current signature is a near-
// duplicate of one of them (isDuplicate, matchedJobID — 0 if none —
// and the source of the matched job, nil if it has none). Matching is
// across all sources, but a match from incomingSourceID's own source is
// preferred: it is returned as soon as one is found, and the first match
// from another source is used only when there is no same-source match.
// This matters because a duplicate is re-stamped only when it belongs to
// the incoming ad's source, so picking another source's job over the ad's
// own would leave the ad's own job unstamped and closed at finish. A zero
// incomingSourceID means no preference: the first match is returned.
// A lookup failure is returned as an error rather than treated as "no
// duplicate found" — silently continuing past it could let a transient
// DB blip insert a genuine near-duplicate as a brand-new row.
func CheckDuplicate(
	ctx context.Context,
	jobPosts *service.JobPostService,
	lshIndexes []LSHIndex,
	currentSig []uint32,
	incomingLocation string,
	jaccardThreshold float64,
	incomingSourceID uint,
) (bool, uint, *uint, error) {
	bucketKeys := make([]string, len(lshIndexes))
	for i, idx := range lshIndexes {
		bucketKeys[i] = idx.BucketKey
	}

	jobs, err := jobPosts.GetJobsByBucketKeys(ctx, bucketKeys)
	if err != nil {
		return false, 0, nil, fmt.Errorf("duplicate lookup: %w", err)
	}

	incLoc := strings.ToLower(strings.TrimSpace(incomingLocation))

	// The first match from another source, kept in case no job of the incoming
	// source matches.
	var (
		otherFound    bool
		otherJobID    uint
		otherSourceID *uint
	)

	for _, job := range jobs {
		dbLoc := strings.ToLower(strings.TrimSpace(job.Location))
		if !locationsCompatible(dbLoc, incLoc) {
			log.Printf("skipping candidate job_id=%d: location mismatch (incoming=%q db=%q)", job.ID, incLoc, dbLoc)
			continue
		}

		dbSig := FromPQArray(job.MetaData.MinhashSignature)
		if len(dbSig) != len(currentSig) {
			continue
		}

		var intersection int
		for i := range currentSig {
			if currentSig[i] == dbSig[i] {
				intersection++
			}
		}

		var jaccardValue float64
		if len(currentSig) > 0 {
			jaccardValue = float64(intersection) / float64(len(currentSig))
		}

		if jaccardValue >= jaccardThreshold {
			log.Printf("duplicate found: jaccard=%.2f matched_job_id=%d", jaccardValue, job.ID)
			sameSource := incomingSourceID != 0 && job.MetaData.SourceID != nil && *job.MetaData.SourceID == incomingSourceID
			if sameSource || incomingSourceID == 0 {
				return true, job.ID, job.MetaData.SourceID, nil
			}
			if !otherFound {
				otherFound, otherJobID, otherSourceID = true, job.ID, job.MetaData.SourceID
			}
		}
	}

	if otherFound {
		return true, otherJobID, otherSourceID, nil
	}
	return false, 0, nil, nil
}
