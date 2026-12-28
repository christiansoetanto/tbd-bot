package util

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// Mirrors the structure the parser relies on: a .rubrica marker whose parent
// holds the reading, with a RESPONSORY marker that must be cut off.
const fixtureHTML = `
<html><body>
<div class="lettura">
  <span class="rubrica">SECOND READING</span>
  From a treatise by Saint Example
  <p>The body of the reading goes here.</p>
  <span class="rubrica">RESPONSORY</span>
  <p>Responsory text that must not appear.</p>
</div>
</body></html>`

func TestParseOfficeOfReadings_UsesSuppliedDateNotToday(t *testing.T) {
	date := time.Date(2025, time.September, 21, 0, 0, 0, 0, time.UTC)

	title, text, err := ParseOfficeOfReadings(strings.NewReader(fixtureHTML), date)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := "Office of Readings for Sunday, 21 September 2025"
	if title != want {
		t.Errorf("title = %q, want %q", title, want)
	}
	if !strings.Contains(text, "The body of the reading goes here.") {
		t.Errorf("reading body missing from text: %q", text)
	}
	if strings.Contains(text, "Responsory text that must not appear.") {
		t.Errorf("responsory was not stripped: %q", text)
	}
	if strings.Contains(text, "SECOND READING") {
		t.Errorf("SECOND READING marker was not stripped: %q", text)
	}
}

// On Memorials that carry a proper-reading rubric, iBreviary leaves the marker
// span open and folds the rubric into it, so the element's text is no longer
// exactly "SECOND READING". Matching on equality silently skipped those days.
func TestParseOfficeOfReadings_MemorialWithRubricInsideMarker(t *testing.T) {
	const memorialHTML = `
<html><body>
<div class="lettura">
  <span class="rubrica">SECOND READING<br><br>The proper reading for this Memorial is given below.</span>
  <p>The body of the memorial reading.</p>
  <span class="rubrica">RESPONSORY</span>
  <p>Responsory text that must not appear.</p>
</div>
</body></html>`

	date := time.Date(2026, time.July, 14, 0, 0, 0, 0, time.UTC)

	_, text, err := ParseOfficeOfReadings(strings.NewReader(memorialHTML), date)
	if err != nil {
		t.Fatalf("memorial page should parse, got error: %v", err)
	}
	if !strings.Contains(text, "The body of the memorial reading.") {
		t.Errorf("reading body missing: %q", text)
	}
	if strings.Contains(text, "Responsory text that must not appear.") {
		t.Errorf("responsory was not stripped: %q", text)
	}
}

func TestParseOfficeOfReadings_ErrorsWhenNoSecondReading(t *testing.T) {
	const noReading = `<html><body><div><span class="rubrica">INVITATORY</span></div></body></html>`

	_, _, err := ParseOfficeOfReadings(strings.NewReader(noReading), time.Now())
	if err == nil {
		t.Fatal("expected an error when the page has no SECOND READING section")
	}
}

// The fixtures are real pages, shortened.
func TestParseOfficeOfReadings_RealPages(t *testing.T) {
	tests := []struct {
		file    string
		want    []string
		notWant []string
		err     error
	}{
		{
			// Every 30 September the marker is "SECPND READING".
			file:    "misspelled_marker",
			want:    []string{"by Saint Jerome, priest", "Ignorance of Scripture is ignorance of Christ"},
			notWant: []string{"SECPND", "READING", "RESPONSORY", "apostle Paul to the Philippians"},
		},
		{
			file:    "two_readings",
			want:    []string{"Either reading may be used.", "Don Antonio Valeriano", "This is what the Virgin of Guadalupe asks"},
			notWant: []string{"RESPONSORY", "TE DEUM", "prophet Isaiah"},
		},
		{
			// No Responsory follows, so the prayer must end the text.
			file:    "notice_only",
			want:    []string{"The proper reading for this Memorial is not yet available"},
			notWant: []string{"CONCLUDING PRAYER", "Kateri", "ACCLAMATION"},
		},
		{
			// The marker is in two spans and the reading in the next element.
			file:    "split_marker",
			want:    []string{"Tractates on the first letter of John", "Our heart longs for God", "for we shall see him as he is._"},
			notWant: []string{"ECOND", "RESPONSORY", "CONCLUDING PRAYER"},
		},
		{
			file:    "missing_marker",
			want:    []string{"by Saint Bernard, abbot", "Where sin abounded grace has overflowed"},
			notWant: []string{"RESPONSORY", "CONCLUDING PRAYER", "Abraham"},
		},
		{file: "first_reading_only", err: ErrNoSecondReading},
		{file: "empty_office", err: ErrNoSecondReading},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			page, err := os.Open("testdata/" + tt.file + ".html")
			if err != nil {
				t.Fatal(err)
			}
			defer page.Close()
			_, text, err := ParseOfficeOfReadings(page, time.Now())
			if !errors.Is(err, tt.err) {
				t.Fatalf("error = %v, want %v", err, tt.err)
			}
			for _, sub := range tt.want {
				if !strings.Contains(text, sub) {
					t.Errorf("text misses %q: %q", sub, text)
				}
			}
			for _, sub := range tt.notWant {
				if strings.Contains(text, sub) {
					t.Errorf("text must not contain %q: %q", sub, text)
				}
			}
		})
	}
}

// 2025-02-23 was stored as a file with two line breaks.
func TestParseOfficeOfReadings_BlankReadingIsNoReading(t *testing.T) {
	const blank = `<div><p><span class="rubrica">SECOND READING</span><br /><br />&nbsp;<br /><span class="rubrica">RESPONSORY</span></p></div>`

	if _, text, err := ParseOfficeOfReadings(strings.NewReader(blank), time.Now()); !errors.Is(err, ErrNoSecondReading) {
		t.Errorf("text = %q, error = %v, want ErrNoSecondReading", text, err)
	}
}

func TestParseOfficeOfReadings_FirstResponsoryInTheSameElement(t *testing.T) {
	const page = `<p><span class="rubrica">FIRST READING</span> One.
<span class="rubrica">RESPONSORY</span> Answer.
<span class="rubrica">SECOND READING</span> Two.
<span class="rubrica">RESPONSORY</span> Answer.</p>`

	_, text, err := ParseOfficeOfReadings(strings.NewReader(page), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(text) != "Two." {
		t.Errorf("text = %q, want only the second reading", text)
	}
}

func TestOfficeOfReadingsPath(t *testing.T) {
	got := OfficeOfReadingsPath(time.Date(2025, time.September, 1, 0, 0, 0, 0, time.UTC))
	want := "2025/09/2025-09-01-Office of Readings for Monday, 01 September 2025.md"
	if got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
}

// The backfill writes one file per date, and those filenames must match what
// the daily cron produces or the same day gets two differently-named files.
func TestOfficeOfReadingsFilename(t *testing.T) {
	date := time.Date(2025, time.September, 21, 0, 0, 0, 0, time.UTC)

	got := OfficeOfReadingsFilename(date)
	want := "2025-09-21-Office of Readings for Sunday, 21 September 2025.md"
	if got != want {
		t.Errorf("filename = %q, want %q", got, want)
	}
}
