// Package readingsrepo reads and writes the office-of-readings GitHub
// repository. The daily job, the catch-up and cmd/backfill all go through it.
package readingsrepo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/avast/retry-go/v4"
	"github.com/christiansoetanto/tbd-bot/util"
)

const defaultBaseURL = "https://api.github.com/repos/christiansoetanto/office-of-readings"

// File is a stored day.
type File struct {
	Path string
	SHA  string
}

type Repo struct {
	BaseURL string
	Token   string
	Client  *http.Client
	// Attempts and Delay control the retry of each call.
	Attempts uint
	Delay    time.Duration
}

func New(token string) *Repo {
	return &Repo{
		BaseURL:  defaultBaseURL,
		Token:    token,
		Client:   &http.Client{Timeout: 30 * time.Second},
		Attempts: 5,
		Delay:    2 * time.Second,
	}
}

// DayOf returns the day (YYYY-MM-DD) that a repository path holds. It accepts
// the old flat path and the YYYY/MM/ path, so it does not matter whether the
// old files were moved yet.
func DayOf(p string) (string, bool) {
	name := path.Base(p)
	if len(name) < len("2006-01-02") {
		return "", false
	}
	date, err := time.Parse("2006-01-02", name[:len("2006-01-02")])
	if err != nil {
		return "", false
	}
	if p != util.OfficeOfReadingsFilename(date) && p != util.OfficeOfReadingsPath(date) {
		return "", false
	}
	return date.Format("2006-01-02"), true
}

// List returns all stored days, keyed by YYYY-MM-DD, with one API call.
func (r *Repo) List(ctx context.Context) (map[string]File, error) {
	var tree struct {
		Truncated bool `json:"truncated"`
		Tree      []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
	}
	body, err := r.call(ctx, http.MethodGet, "git/trees/master?recursive=1", nil)
	if err != nil {
		return nil, fmt.Errorf("list readings: %w", err)
	}
	if err := json.Unmarshal(body, &tree); err != nil {
		return nil, fmt.Errorf("list readings: %w", err)
	}
	// A partial list would make present days look missing.
	if tree.Truncated {
		return nil, errors.New("list readings: GitHub truncated the tree")
	}
	days := make(map[string]File, len(tree.Tree))
	for _, entry := range tree.Tree {
		if day, ok := DayOf(entry.Path); ok && entry.Type == "blob" {
			days[day] = File{Path: entry.Path, SHA: entry.SHA}
		}
	}
	return days, nil
}

// Create commits a new day to the default branch. It never changes a file that
// exists: GitHub refuses that without a sha, and this counts as success. So it
// is safe to repeat a call whose answer was lost.
func (r *Repo) Create(ctx context.Context, date time.Time, text string) error {
	err := r.put(ctx, util.OfficeOfReadingsPath(date), "", date, text)
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.status == http.StatusUnprocessableEntity && strings.Contains(apiErr.message, `"sha" wasn't supplied`) {
		return nil
	}
	return err
}

// Overwrite replaces a stored day in the place where it is now.
func (r *Repo) Overwrite(ctx context.Context, file File, date time.Time, text string) error {
	return r.put(ctx, file.Path, file.SHA, date, text)
}

func (r *Repo) put(ctx context.Context, filePath, sha string, date time.Time, text string) error {
	payload := map[string]string{
		"message": fmt.Sprintf("add office of readings for %s", date.Format("2006-01-02")),
		"content": base64.StdEncoding.EncodeToString([]byte(text)),
	}
	// GitHub rejects a create that has a sha and an update that has none.
	if sha != "" {
		payload["sha"] = sha
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	segments := strings.Split(filePath, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	if _, err := r.call(ctx, http.MethodPut, "contents/"+strings.Join(segments, "/"), body); err != nil {
		return fmt.Errorf("write %s: %w", filePath, err)
	}
	return nil
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub HTTP %d: %s", e.status, e.message)
}

// call sends one API request and retries what can pass by itself: network
// errors, 5xx, rate limits and write conflicts. A bad token is not retried.
func (r *Repo) call(ctx context.Context, method, apiPath string, body []byte) ([]byte, error) {
	return retry.DoWithData(func() ([]byte, error) {
		return r.callOnce(ctx, method, apiPath, body)
	},
		retry.Context(ctx),
		retry.Attempts(r.Attempts),
		retry.Delay(r.Delay),
		retry.DelayType(retry.BackOffDelay),
		retry.LastErrorOnly(true),
		retry.RetryIf(func(err error) bool {
			var apiErr *apiError
			if !errors.As(err, &apiErr) {
				return true
			}
			return apiErr.status >= 500 || apiErr.status == http.StatusTooManyRequests || apiErr.status == http.StatusConflict
		}),
	)
}

func (r *Repo) callOnce(ctx context.Context, method, apiPath string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.BaseURL+"/"+apiPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.Token)

	res, err := r.Client.Do(req)
	if err != nil {
		util.IncExternalAPIFailure("github", "transport_error")
		return nil, err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	if err != nil {
		util.IncExternalAPIFailure("github", "transport_error")
		return nil, err
	}
	if res.StatusCode >= 400 {
		var parsed struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(answer, &parsed) != nil || parsed.Message == "" {
			parsed.Message = http.StatusText(res.StatusCode)
		}
		// 422 is the expected answer for a file that exists, not an outage. A
		// revoked token lands here as reason="unauthorized", which is what
		// went unnoticed for four days starting 2026-07-30.
		if res.StatusCode != http.StatusUnprocessableEntity {
			util.IncExternalAPIFailure("github", util.HTTPFailureReason(res.StatusCode))
		}
		return nil, &apiError{status: res.StatusCode, message: parsed.Message}
	}
	return answer, nil
}
