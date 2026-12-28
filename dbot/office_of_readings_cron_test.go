package dbot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/christiansoetanto/tbd-bot/readingsrepo"
	"github.com/christiansoetanto/tbd-bot/util"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// fakeWorld is iBreviary and the GitHub API in one server.
type fakeWorld struct {
	mu      sync.Mutex
	files   []string
	noText  map[string]bool // days without a second reading, as 2026-12-28
	listed  int
	written []string
	asked   []string
}

func (f *fakeWorld) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/opzioni.php":
		day := r.FormValue("anno") + "-" + r.FormValue("mese") + "-" + r.FormValue("giorno")
		http.SetCookie(w, &http.Cookie{Name: "day", Value: day})
		fmt.Fprintf(w, `<input name="giorno" value="%s"><select name="mese"><option value="%s" selected></option></select><input name="anno" value="%s">`,
			r.FormValue("giorno"), r.FormValue("mese"), r.FormValue("anno"))
	case r.URL.Path == "/breviario.php":
		cookie, _ := r.Cookie("day")
		f.asked = append(f.asked, cookie.Value)
		if !f.noText[cookie.Value] {
			fmt.Fprint(w, `<p><span class="rubrica">SECOND READING</span> Text.</p>`)
		}
	case strings.HasPrefix(r.URL.Path, "/git/trees/"):
		f.listed++
		var entries []string
		for _, file := range f.files {
			entries = append(entries, fmt.Sprintf(`{"path": %q, "type": "blob", "sha": "s"}`, file))
		}
		fmt.Fprintf(w, `{"tree": [%s]}`, strings.Join(entries, ","))
	case r.Method == http.MethodPut:
		file := strings.TrimPrefix(r.URL.Path, "/contents/")
		f.files = append(f.files, file)
		f.written = append(f.written, file)
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

var testToday = time.Date(2026, time.December, 29, 0, 0, 0, 0, time.UTC)

// newTestReadings starts with all days of the window except the missing ones.
// Odd days are at the old flat path.
func newTestReadings(t *testing.T, missing ...string) (*officeOfReadings, *fakeWorld) {
	t.Helper()
	world := &fakeWorld{noText: map[string]bool{}}
	for i := 0; i < catchUpDays; i++ {
		date := testToday.AddDate(0, 0, -i)
		switch {
		case slices.Contains(missing, date.Format("2006-01-02")):
		case date.Day()%2 == 1:
			world.files = append(world.files, util.OfficeOfReadingsFilename(date))
		default:
			world.files = append(world.files, util.OfficeOfReadingsPath(date))
		}
	}
	server := httptest.NewServer(world)
	t.Cleanup(server.Close)

	breviary := util.NewBreviary()
	breviary.BaseURL = server.URL
	breviary.Delay = time.Millisecond
	repo := readingsrepo.New("test")
	repo.BaseURL = server.URL
	repo.Delay = time.Millisecond
	return &officeOfReadings{
		breviary: breviary,
		repo:     repo,
		now:      func() time.Time { return testToday.Add(6 * time.Hour) },
	}, world
}

func missingDays(age string) float64 {
	return testutil.ToFloat64(util.OfficeOfReadingsMissingDays.WithLabelValues(age))
}

func TestCatchUp_FillsGapsAndSkipsPresentDays(t *testing.T) {
	o, world := newTestReadings(t, "2026-12-24", "2026-12-28")

	o.catchUp(context.Background(), nil)

	want := []string{
		"2026/12/2026-12-28-Office of Readings for Monday, 28 December 2026.md",
		"2026/12/2026-12-24-Office of Readings for Thursday, 24 December 2026.md",
	}
	if !slices.Equal(world.written, want) {
		t.Errorf("written %q, want %q", world.written, want)
	}
	if want := []string{"2026-12-28", "2026-12-24"}; !slices.Equal(world.asked, want) {
		t.Errorf("asked iBreviary for %q, want %q", world.asked, want)
	}
	if world.listed != 1 {
		t.Errorf("%d list calls, want 1", world.listed)
	}
	if missingDays("today") != 0 || missingDays("older") != 0 {
		t.Errorf("missing today=%v older=%v, want 0", missingDays("today"), missingDays("older"))
	}
}

func TestCatchUp_CountsDaysThatStayMissing(t *testing.T) {
	o, world := newTestReadings(t, "2026-12-24", "2026-12-28", "2026-12-29")
	world.noText["2026-12-28"] = true
	world.noText["2026-12-29"] = true

	o.catchUp(context.Background(), nil)

	if len(world.written) != 1 || !strings.Contains(world.written[0], "2026-12-24") {
		t.Errorf("written %q, want only 2026-12-24", world.written)
	}
	if missingDays("today") != 1 || missingDays("older") != 1 {
		t.Errorf("missing today=%v older=%v, want 1 and 1", missingDays("today"), missingDays("older"))
	}
}

func TestCatchUp_UsesTheReadingOfTheDailyJob(t *testing.T) {
	o, world := newTestReadings(t, "2026-12-29")

	o.catchUp(context.Background(), map[string]string{"2026-12-29": "Text."})

	if len(world.asked) != 0 {
		t.Errorf("asked iBreviary again for %q", world.asked)
	}
	if len(world.written) != 1 {
		t.Errorf("written %q, want today", world.written)
	}
}

// Two runs at once must not write a day two times. Run with -race.
func TestCatchUp_RunsDoNotOverlap(t *testing.T) {
	o, world := newTestReadings(t, "2026-12-24", "2026-12-28")

	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o.catchUp(context.Background(), nil)
		}()
	}
	wg.Wait()

	if len(world.written) != 2 {
		t.Errorf("written %q, want two files", world.written)
	}
}
