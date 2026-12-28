package util

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var fetchDay = time.Date(2026, time.December, 24, 0, 0, 0, 0, time.UTC)

const (
	readingPage = `<p><span class="rubrica">SECOND READING</span> The reading. <span class="rubrica">RESPONSORY</span></p>`
	emptyPage   = `<p><span class="sezione">Office of Readings</span></p>`
)

// fakeBreviary keeps the day in the session, as iBreviary does. office answers
// the n-th request for the office page, counted from 1.
func fakeBreviary(t *testing.T, office func(n int, w http.ResponseWriter, r *http.Request)) (b *Breviary, requests *int) {
	t.Helper()
	requests = new(int)
	mux := http.NewServeMux()
	mux.HandleFunc("/opzioni.php", func(w http.ResponseWriter, r *http.Request) {
		day := r.FormValue("anno") + "-" + r.FormValue("mese") + "-" + r.FormValue("giorno")
		http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: day})
		fmt.Fprintf(w, `<input name="giorno" value="%s"><select name="mese"><option value="1">January</option><option value="%s" selected="selected">x</option></select><input name="anno" value="%s">`,
			r.FormValue("giorno"), r.FormValue("mese"), r.FormValue("anno"))
	})
	mux.HandleFunc("/breviario.php", func(w http.ResponseWriter, r *http.Request) {
		*requests++
		if cookie, err := r.Cookie("PHPSESSID"); err != nil || cookie.Value != "2026-12-24" {
			t.Errorf("office read without the wanted day in the session: %v, %v", cookie, err)
		}
		office(*requests, w, r)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return &Breviary{
		BaseURL:        server.URL,
		Transport:      server.Client().Transport,
		RequestTimeout: 100 * time.Millisecond,
		Budget:         10 * time.Second,
		Attempts:       4,
		EmptyAttempts:  2,
		Delay:          time.Millisecond,
		MaxDelay:       5 * time.Millisecond,
	}, requests
}

func wantReading(t *testing.T, b *Breviary) {
	t.Helper()
	title, text, err := b.Fetch(context.Background(), fetchDay)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.TrimSpace(text) != "The reading." || title != "Office of Readings for Thursday, 24 December 2026" {
		t.Errorf("got %q, %q", title, text)
	}
}

// failFirst fails the first n connections before they reach the server, as the
// DNS errors of 2026-10-25 and 2026-12-24 did.
type failFirst struct {
	n    int
	next http.RoundTripper
}

func (f *failFirst) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.n > 0 {
		f.n--
		return nil, &net.DNSError{Err: "server misbehaving", Name: r.URL.Host}
	}
	return f.next.RoundTrip(r)
}

func TestBreviaryFetch_RetriesDNSError(t *testing.T) {
	b, _ := fakeBreviary(t, func(_ int, w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, readingPage) })
	b.Transport = &failFirst{n: 2, next: b.Transport}
	var reported int
	b.OnRetry = func(time.Time, uint, error) { reported++ }

	wantReading(t, b)
	if reported != 2 {
		t.Errorf("OnRetry called %d times, want 2", reported)
	}
}

func TestBreviaryFetch_RetriesTimeoutServerErrorAndEmptyPage(t *testing.T) {
	tests := map[string]func(w http.ResponseWriter, r *http.Request){
		"timeout": func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		},
		"server error": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"empty page":   func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, emptyPage) },
	}
	for name, fail := range tests {
		t.Run(name, func(t *testing.T) {
			b, requests := fakeBreviary(t, func(n int, w http.ResponseWriter, r *http.Request) {
				if n == 1 {
					fail(w, r)
					return
				}
				fmt.Fprint(w, readingPage)
			})
			wantReading(t, b)
			if *requests != 2 {
				t.Errorf("%d requests, want 2", *requests)
			}
		})
	}
}

func TestBreviaryFetch_StopsAtItsLimits(t *testing.T) {
	tests := []struct {
		name         string
		office       func(w http.ResponseWriter)
		wantRequests int
		wantEmpty    bool
	}{
		{"server error", func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, 4, false},
		{"no reading", func(w http.ResponseWriter) { fmt.Fprint(w, emptyPage) }, 2, true},
		{"not found is not retried", func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, requests := fakeBreviary(t, func(_ int, w http.ResponseWriter, _ *http.Request) { tt.office(w) })
			_, _, err := b.Fetch(context.Background(), fetchDay)
			if err == nil {
				t.Fatal("expected an error")
			}
			if errors.Is(err, ErrNoSecondReading) != tt.wantEmpty {
				t.Errorf("error = %v", err)
			}
			if !strings.Contains(err.Error(), "2026-12-24") {
				t.Errorf("error does not name the day: %v", err)
			}
			if *requests != tt.wantRequests {
				t.Errorf("%d requests, want %d", *requests, tt.wantRequests)
			}
		})
	}
}

// The budget must win over a long pause, and the error must keep the cause.
func TestBreviaryFetch_StopsAtTheBudget(t *testing.T) {
	b, _ := fakeBreviary(t, func(_ int, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	b.Delay, b.MaxDelay, b.Budget = time.Hour, time.Hour, 200*time.Millisecond

	start := time.Now()
	_, _, err := b.Fetch(context.Background(), fetchDay)
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Errorf("error = %v, want the HTTP 502", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %v, the budget is %v", time.Since(start), b.Budget)
	}
}

// A lost session makes iBreviary answer with its own today.
func TestCheckSelectedDate(t *testing.T) {
	const options = `<input name="giorno" value="24"><select name="mese"><option value="1">January</option><option value="12" selected="selected">December</option></select><input name="anno" value="2026">`

	if err := checkSelectedDate(options, fetchDay); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if err := checkSelectedDate(options, fetchDay.AddDate(0, 0, -1)); err == nil {
		t.Error("expected an error for another day")
	}
}
