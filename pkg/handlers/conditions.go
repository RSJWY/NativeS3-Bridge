package handlers

import (
	"net/http"
	"strings"
	"time"

	"github.com/RSJWY/NativeS3-Bridge/pkg/storage"
)

type conditionOutcome int

const (
	conditionProceed conditionOutcome = iota
	conditionNotModified
	conditionPreconditionFailed
)

type etagCondition struct {
	wildcard bool
	tags     []string
}

func (c etagCondition) matches(etag string) bool {
	if c.wildcard {
		return true
	}
	normalized := normalizeETagValue(etag)
	for _, tag := range c.tags {
		if tag == normalized {
			return true
		}
	}
	return false
}

func normalizeETagValue(etag string) string {
	value := strings.TrimSpace(etag)
	if strings.HasPrefix(value, "W/") {
		value = strings.TrimSpace(strings.TrimPrefix(value, "W/"))
	}
	if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
		value = value[1 : len(value)-1]
	}
	return value
}

func parseETagCondition(raw string, strong bool) etagCondition {
	var condition etagCondition
	for _, part := range strings.Split(raw, ",") {
		value := strings.TrimSpace(part)
		if value == "" || (strong && strings.HasPrefix(value, "W/")) {
			continue
		}
		if value == "*" {
			condition.wildcard = true
			continue
		}
		condition.tags = append(condition.tags, normalizeETagValue(value))
	}
	return condition
}

// headerValue returns the joined header value and whether the header was
// present at all (an explicitly empty header is still "present").
func headerValue(r *http.Request, name string) (string, bool) {
	values, ok := r.Header[http.CanonicalHeaderKey(name)]
	if !ok {
		return "", false
	}
	return strings.Join(values, ","), true
}

func parseConditionTime(raw string) (time.Time, bool) {
	parsed, err := http.ParseTime(strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	return parsed.UTC(), true
}

// evaluateConditions applies S3's conditional request rules against the
// current object snapshot (info == nil means the object does not exist).
//
// Evaluation order follows RFC 9110 / S3:
//  1. If-Match (if absent: If-Unmodified-Since)
//  2. If-None-Match (if absent and GET/HEAD: If-Modified-Since)
//
// The caller must hold the per-object key lock for the whole
// evaluate+mutate (or evaluate+open) sequence.
func evaluateConditions(r *http.Request, info *storage.ObjectInfo, method string) conditionOutcome {
	exists := info != nil

	if raw, ok := headerValue(r, "If-Match"); ok {
		condition := parseETagCondition(raw, true)
		if !exists || !condition.matches(info.ETag) {
			return conditionPreconditionFailed
		}
	} else if raw, ok := headerValue(r, "If-Unmodified-Since"); ok && exists {
		if since, valid := parseConditionTime(raw); valid {
			if info.LastModified.UTC().Truncate(time.Second).After(since) {
				return conditionPreconditionFailed
			}
		}
	}

	if raw, ok := headerValue(r, "If-None-Match"); ok {
		condition := parseETagCondition(raw, false)
		if exists && condition.matches(info.ETag) {
			if method == http.MethodGet || method == http.MethodHead {
				return conditionNotModified
			}
			return conditionPreconditionFailed
		}
	} else if method == http.MethodGet || method == http.MethodHead {
		if raw, ok := headerValue(r, "If-Modified-Since"); ok && exists {
			if since, valid := parseConditionTime(raw); valid {
				if !info.LastModified.UTC().Truncate(time.Second).After(since) {
					return conditionNotModified
				}
			}
		}
	}

	return conditionProceed
}

func writeConditionOutcome(w http.ResponseWriter, r *http.Request, info *storage.ObjectInfo, outcome conditionOutcome) {
	switch outcome {
	case conditionNotModified:
		SetStandardHeaders(w)
		if info != nil {
			w.Header().Set("ETag", quoteETag(info.ETag))
			w.Header().Set("Last-Modified", info.LastModified.UTC().Format(http.TimeFormat))
		}
		w.WriteHeader(http.StatusNotModified)
	case conditionPreconditionFailed:
		WriteS3Error(w, "PreconditionFailed", http.StatusPreconditionFailed, r.URL.Path)
	}
}
