package readingsrepo

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var day = time.Date(2026, time.July, 28, 0, 0, 0, 0, time.UTC)

const (
	flatPath   = "2026-07-28-Office of Readings for Tuesday, 28 July 2026.md"
	folderPath = "2026/07/" + flatPath
)

func fakeGitHub(t *testing.T, handler http.HandlerFunc) *Repo {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	repo := New("test")
	repo.BaseURL = server.URL
	repo.Delay = time.Millisecond
	return repo
}

func TestDayOf(t *testing.T) {
	for p, want := range map[string]string{
		flatPath:              "2026-07-28",
		folderPath:            "2026-07-28",
		"2026/08/" + flatPath: "",
		"README.md":           "",
		"2026-07-28.md":       "",
		"2026/07":             "",
	} {
		if got, ok := DayOf(p); got != want || ok != (want != "") {
			t.Errorf("DayOf(%q) = %q, %v, want %q", p, got, ok, want)
		}
	}
}

func TestList_RefusesAPartialTree(t *testing.T) {
	repo := fakeGitHub(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"truncated": true, "tree": []}`)
	})
	if _, err := repo.List(context.Background()); err == nil {
		t.Error("a truncated tree must be an error, or present days look missing")
	}
}

// GitHub rejects a create that has a sha and an update that has none.
func TestWrite_PathAndPayload(t *testing.T) {
	var gotPath string
	var got map[string]string
	repo := fakeGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, got = r.URL.Path, nil
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusCreated)
	})

	if err := repo.Create(context.Background(), day, "body"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/contents/"+folderPath {
		t.Errorf("created %q", gotPath)
	}
	if _, present := got["sha"]; present {
		t.Error("a create must not send a sha")
	}
	if decoded, _ := base64.StdEncoding.DecodeString(got["content"]); string(decoded) != "body" {
		t.Errorf("content = %q", decoded)
	}
	if got["message"] != "add office of readings for 2026-07-28" {
		t.Errorf("message = %q", got["message"])
	}

	if err := repo.Overwrite(context.Background(), File{Path: flatPath, SHA: "abc123"}, day, "body"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/contents/"+flatPath || got["sha"] != "abc123" {
		t.Errorf("overwrote %q with sha %q", gotPath, got["sha"])
	}
}

func TestCreate_Retry(t *testing.T) {
	const exists = `{"message": "Invalid request.\n\n\"sha\" wasn't supplied."}`
	tests := []struct {
		name      string
		answers   []int
		wantErr   bool
		wantCalls int
	}{
		{"server error, then the first write is found", []int{502, 422}, false, 2},
		{"bad token is not retried", []int{401}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			repo := fakeGitHub(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.answers[min(calls, len(tt.answers)-1)])
				calls++
				fmt.Fprint(w, exists)
			})
			err := repo.Create(context.Background(), day, "body")
			if (err != nil) != tt.wantErr {
				t.Errorf("error = %v", err)
			}
			if calls != tt.wantCalls {
				t.Errorf("%d calls, want %d", calls, tt.wantCalls)
			}
		})
	}
}
