package util

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	md "github.com/JohannesKaufmann/html-to-markdown"
	"github.com/PuerkitoBio/goquery"
	"github.com/avast/retry-go/v4"
	"github.com/bwmarrin/discordgo"
)

const (
	breviaryBaseURL = "https://www.ibreviary.com/m2"

	// iBreviary picks the language and hymn variant from the same options form
	// that carries the date, so both have to be sent together.
	breviaryLang = "en"
)

// ErrNoSecondReading means iBreviary answered, but the page holds no second
// reading. It is retried because the site sometimes serves an empty office for
// a day and repairs it later.
var ErrNoSecondReading = errors.New("no second reading found")

// secondReadingMarker also accepts one wrong letter: the page of 30 September
// (Saint Jerome) says "SECPND READING" every year.
var secondReadingMarker = regexp.MustCompile(`SEC[A-Z]ND READING`)

// readingEnd matches the headings that can follow the second reading. A
// Memorial without a proper reading has no Responsory, so the prayer follows.
var readingEnd = regexp.MustCompile(`RESPONSORY|TE DEUM|CONCLUDING PRAYER`)

// officeOfReadingsTitle renders the human title for a given day. The daily cron
// and the backfill must agree on this, since it also forms part of the filename.
func officeOfReadingsTitle(date time.Time) string {
	return fmt.Sprintf("Office of Readings for %s", date.Format("Monday, 02 January 2006"))
}

// OfficeOfReadingsFilename is the name of a day's file, without its folder. Files
// written before the year and month folders existed sit at the root under it.
func OfficeOfReadingsFilename(date time.Time) string {
	return fmt.Sprintf("%s-%s.md", date.Format("2006-01-02"), officeOfReadingsTitle(date))
}

// OfficeOfReadingsPath is where a day's file goes in the readings repository:
// YYYY/MM/<filename>. Every writer must use it.
func OfficeOfReadingsPath(date time.Time) string {
	return date.Format("2006/01/") + OfficeOfReadingsFilename(date)
}

// ParseOfficeOfReadings extracts the second reading from an iBreviary page. The
// date is supplied rather than read from the clock so the same parser serves
// both the daily cron and backfills of past days.
func ParseOfficeOfReadings(r io.Reader, date time.Time) (title string, text string, err error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return "", "", err
	}

	title = officeOfReadingsTitle(date)
	block, marker := findSecondReading(doc)
	converter := md.NewConverter("", true, nil)
	// Usually one element holds all of the reading, but some pages put only the
	// heading in it (2025-02-21), so read on until a heading ends the reading.
	for first := true; block.Length() > 0 && !block.Is("hr"); block = block.Next() {
		part := converter.Convert(block)
		if first {
			// Cut before the marker: the first reading has a Responsory too,
			// and it can share the element.
			if marker != "" {
				_, part, _ = strings.Cut(part, marker)
			}
			first = false
		} else {
			part = "\n\n" + part
		}
		if end := readingEnd.FindStringIndex(part); end != nil {
			text += part[:end[0]]
			break
		}
		text += part
	}

	// A blank reading is no reading. 2025-02-23 was stored as two line breaks
	// because only the empty string was refused.
	if strings.TrimSpace(text) == "" {
		return "", "", ErrNoSecondReading
	}
	return title, text, nil
}

// findSecondReading returns the element where the second reading starts, and its
// marker. The marker is searched in the text of the whole element, because the
// site can fold a rubric into the marker span (Memorials with a proper reading)
// or split the marker over two spans (2025-02-21).
func findSecondReading(doc *goquery.Document) (block *goquery.Selection, marker string) {
	blocks := doc.Find(".rubrica").Parent()
	block = blocks.FilterFunction(func(_ int, s *goquery.Selection) bool {
		return secondReadingMarker.MatchString(s.Text())
	}).First()
	if block.Length() > 0 {
		return block, secondReadingMarker.FindString(block.Text())
	}
	// 2025-01-29 has the reading but no marker. Accept the element after the
	// first reading only if it starts with a bold source line and has its own
	// Responsory, as each second reading does.
	next := blocks.FilterFunction(func(_ int, s *goquery.Selection) bool {
		return strings.Contains(s.Text(), "FIRST READING")
	}).First().Next()
	if next.Children().First().Is("strong") && strings.Contains(next.Text(), "RESPONSORY") {
		return next, ""
	}
	return next.Slice(0, 0), ""
}

// Breviary reads the Office of Readings from iBreviary and retries failures.
type Breviary struct {
	BaseURL string
	// Transport is shared by all requests, so that they reuse one connection.
	// iBreviary answers in less than a second, but it drops about every third
	// new connection made within a minute, and that looks like a slow site.
	Transport http.RoundTripper
	// RequestTimeout limits one request, Budget all attempts for one day.
	RequestTimeout time.Duration
	Budget         time.Duration
	Attempts       uint
	// EmptyAttempts is the lower limit for pages without a second reading:
	// asking again at once rarely helps, the later catch-up runs do.
	EmptyAttempts uint
	// Delay is the first pause. It doubles after each attempt up to MaxDelay.
	Delay    time.Duration
	MaxDelay time.Duration
	// OnRetry, if set, is told about each failed attempt that can be retried.
	OnRetry func(date time.Time, attempt uint, err error)
}

// NewBreviary returns a client with the production limits.
func NewBreviary() *Breviary {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A good connect takes 0.2 s. A dropped one never completes, so give up
	// early and leave the time to the next attempt.
	transport.DialContext = (&net.Dialer{Timeout: 15 * time.Second}).DialContext
	return &Breviary{
		BaseURL:        breviaryBaseURL,
		Transport:      transport,
		RequestTimeout: 45 * time.Second,
		Budget:         4 * time.Minute,
		Attempts:       5,
		EmptyAttempts:  3,
		Delay:          15 * time.Second,
		MaxDelay:       time.Minute,
	}
}

// Fetch returns the second reading of a day. It retries network errors,
// timeouts, 5xx and 429 answers and pages without a second reading, within Budget.
// The error of the last attempt is wrapped in the returned error.
func (b *Breviary) Fetch(ctx context.Context, date time.Time) (title string, text string, err error) {
	ctx, cancel := context.WithTimeout(ctx, b.Budget)
	defer cancel()

	var attempts, empty uint
	var last error
	err = retry.Do(func() error {
		attempts++
		title, text, last = b.fetchOnce(ctx, date)
		if errors.Is(last, ErrNoSecondReading) {
			empty++
		}
		return last
	},
		retry.Context(ctx),
		retry.Attempts(b.Attempts),
		// Not retry.AttemptsForError: it still waits after its last attempt.
		retry.RetryIf(func(err error) bool {
			return retry.IsRecoverable(err) && empty < b.EmptyAttempts
		}),
		retry.Delay(b.Delay),
		retry.MaxDelay(b.MaxDelay),
		retry.DelayType(retry.BackOffDelay),
		retry.OnRetry(func(_ uint, err error) {
			if b.OnRetry != nil {
				b.OnRetry(date, attempts, err)
			}
		}),
	)
	if err != nil {
		if last == nil {
			last = err
		}
		return "", "", fmt.Errorf("office of readings for %s, %d attempt(s): %w", date.Format("2006-01-02"), attempts, last)
	}
	return title, text, nil
}

// fetchOnce reads one day. iBreviary has no date query parameter: the chosen
// day lives in the PHP session. So this posts the date to the options form,
// which also creates the session, and then reads the office with its cookie.
func (b *Breviary) fetchOnce(ctx context.Context, date time.Time) (title string, text string, err error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return "", "", err
	}
	client := &http.Client{Jar: jar, Transport: b.Transport, Timeout: b.RequestTimeout}

	form := url.Values{
		"lang":   {breviaryLang},
		"giorno": {fmt.Sprintf("%d", date.Day())},
		"mese":   {fmt.Sprintf("%d", int(date.Month()))},
		"anno":   {fmt.Sprintf("%d", date.Year())},
		"ok":     {"ok"},
	}
	options, err := breviaryRequest(ctx, client, http.MethodPost, b.BaseURL+"/opzioni.php", form)
	if err != nil {
		return "", "", fmt.Errorf("set date: %w", err)
	}
	if err := checkSelectedDate(options, date); err != nil {
		return "", "", err
	}

	page, err := breviaryRequest(ctx, client, http.MethodGet, b.BaseURL+"/breviario.php?s=ufficio_delle_letture", nil)
	if err != nil {
		return "", "", fmt.Errorf("read office: %w", err)
	}
	return ParseOfficeOfReadings(strings.NewReader(page), date)
}

// checkSelectedDate makes sure that the session holds the wanted day. The office
// page does not show its date, so without this check a lost session would store
// the reading of today under another day.
func checkSelectedDate(options string, date time.Time) error {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(options))
	if err != nil {
		return err
	}
	got := fmt.Sprintf("%s-%s-%s",
		doc.Find(`input[name="anno"]`).AttrOr("value", "?"),
		doc.Find(`select[name="mese"] option[selected]`).AttrOr("value", "?"),
		doc.Find(`input[name="giorno"]`).AttrOr("value", "?"))
	if want := date.Format("2006-1-2"); got != want {
		return fmt.Errorf("ibreviary selected day %s, want %s", got, want)
	}
	return nil
}

func breviaryRequest(ctx context.Context, client *http.Client, method, target string, form url.Values) (string, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	// Read to the end also for errors: only then is the connection reused.
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		err := fmt.Errorf("ibreviary returned HTTP %d", res.StatusCode)
		if res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests {
			return "", retry.Unrecoverable(err)
		}
		return "", err
	}
	return string(body), nil
}

// GenerateOfficeOfReadingsEmbeds fetches the reading of today for the slash
// commands. Their reply is deferred, so there is time for the retries.
func GenerateOfficeOfReadingsEmbeds() ([]*discordgo.MessageEmbed, error) {
	title, text, err := NewBreviary().Fetch(context.Background(), time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return OfficeOfReadingsEmbeds(title, text), nil
}

// OfficeOfReadingsEmbeds splits a reading into Discord embeds.
func OfficeOfReadingsEmbeds(title, text string) []*discordgo.MessageEmbed {
	var embeds []*discordgo.MessageEmbed
	const lengthLimit = 3000
	isContinueFromBefore := false
	for len(text) > 0 {
		min := int(math.Min(float64(len(text)), lengthLimit))
		chunk := text[0:min]
		currentTitle := title
		if isContinueFromBefore {
			currentTitle = currentTitle + " (continued)"
			chunk = "..." + chunk
		}
		if len(text) > lengthLimit {
			chunk = chunk + "... (continued)"
			isContinueFromBefore = true
		} else {
			isContinueFromBefore = false
		}

		embed := EmbedBuilder(currentTitle, chunk)
		embeds = append(embeds, embed)
		text = text[min:]
	}
	return embeds
}
