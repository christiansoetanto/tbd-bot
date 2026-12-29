package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/christiansoetanto/tbd-bot/readingsrepo"
	"github.com/christiansoetanto/tbd-bot/util"
)

func TestResolveDates_List(t *testing.T) {
	got, err := resolveDates(config{dates: "2026-10-25, 2024-09-30"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[0].Equal(day(2026, time.October, 25)) || !got[1].Equal(day(2024, time.September, 30)) {
		t.Errorf("got %v", got)
	}
	if _, err := resolveDates(config{dates: "2026-13-01"}); err == nil {
		t.Error("expected an error for a bad date")
	}
	if _, err := resolveDates(config{dates: "2026-10-25", days: 1}); err == nil {
		t.Error("expected an error for two selectors")
	}
}

func TestFolder(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	flat, fresh := day(2026, time.October, 25), day(2026, time.October, 26)
	flatPath := util.OfficeOfReadingsFilename(flat)
	if err := os.WriteFile(filepath.Join(root, flatPath), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	f := folder(root)
	if err := f.Create(ctx, fresh, "new"); err != nil {
		t.Fatal(err)
	}
	present, err := f.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]readingsrepo.File{
		"2026-10-25": {Path: flatPath},
		"2026-10-26": {Path: util.OfficeOfReadingsPath(fresh)},
	}
	if len(present) != 2 || present["2026-10-25"] != want["2026-10-25"] || present["2026-10-26"] != want["2026-10-26"] {
		t.Errorf("present = %v, want %v", present, want)
	}
	// Present days are not fetched, so no server is needed.
	if failed := run(ctx, config{}, nil, f, []time.Time{flat, fresh}); failed != 0 {
		t.Errorf("%d failed", failed)
	}
}
