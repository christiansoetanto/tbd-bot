// Command backfill fills gaps in the office-of-readings repository.
//
// Each date costs two requests to iBreviary: one to set the date, one to read
// the office. A failed date is retried in the same way as in the bot. Dates are
// paced by --delay and run strictly one at a time; there is no concurrency here
// on purpose, because the point is to be gentle with a small volunteer-run site.
//
// Typical staged use, checking the result between runs:
//
//	go run ./cmd/backfill --days 1  --dry-run
//	go run ./cmd/backfill --days 1
//	go run ./cmd/backfill --days 7
//	go run ./cmd/backfill --from 2025-09-20
//
// To fill a local clone of the repository, without a GitHub token:
//
//	go run ./cmd/backfill --dates 2026-10-25,2026-12-24 --out ../office-of-readings
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/christiansoetanto/tbd-bot/readingsrepo"
	"github.com/christiansoetanto/tbd-bot/util"
)

type config struct {
	from   string
	to     string
	days   int
	dates  string
	delay  time.Duration
	dryRun bool
	force  bool
	limit  int
	out    string
}

// store is where the readings go: GitHub or a local folder.
type store interface {
	List(ctx context.Context) (map[string]readingsrepo.File, error)
	Create(ctx context.Context, date time.Time, text string) error
	Overwrite(ctx context.Context, file readingsrepo.File, date time.Time, text string) error
}

func main() {
	var cfg config
	flag.StringVar(&cfg.from, "from", "", "oldest date to backfill, YYYY-MM-DD (mutually exclusive with --days and --dates)")
	flag.StringVar(&cfg.to, "to", "", "newest date to backfill, YYYY-MM-DD (default: yesterday)")
	flag.IntVar(&cfg.days, "days", 0, "backfill this many days ending at --to, walking backwards")
	flag.StringVar(&cfg.dates, "dates", "", "backfill exactly these dates, YYYY-MM-DD separated by commas")
	flag.DurationVar(&cfg.delay, "delay", 6*time.Second, "pause between dates; keep this generous, iBreviary is a small site")
	flag.BoolVar(&cfg.dryRun, "dry-run", false, "fetch and parse but write nothing")
	flag.BoolVar(&cfg.force, "force", false, "overwrite a date that already has a file (default is to skip)")
	flag.IntVar(&cfg.limit, "limit", 0, "stop after this many dates (0 = no limit)")
	flag.StringVar(&cfg.out, "out", "", "write to this local folder instead of GitHub; needs no token")
	flag.Parse()

	var target store
	mode := "WRITING to GitHub"
	switch token := os.Getenv("GITHUBAPITOKEN"); {
	case cfg.dryRun:
		mode = "DRY RUN, nothing will be written"
	case cfg.out != "":
		target = folder(cfg.out)
		mode = "WRITING to folder " + cfg.out
	case token == "":
		log.Fatal("GITHUBAPITOKEN is not set; export it or pass --out or --dry-run")
	default:
		target = readingsrepo.New(token)
	}

	dates, err := resolveDates(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if len(dates) == 0 {
		log.Fatal("no dates selected; pass --days, --from or --dates")
	}
	if cfg.limit > 0 && len(dates) > cfg.limit {
		dates = dates[:cfg.limit]
	}

	log.Printf("%d date(s), %s -> %s, %v between dates. %s.",
		len(dates),
		dates[0].Format("2006-01-02"),
		dates[len(dates)-1].Format("2006-01-02"),
		cfg.delay, mode)

	breviary := util.NewBreviary()
	breviary.OnRetry = func(date time.Time, attempt uint, err error) {
		log.Printf("          %s  attempt %d failed: %v", date.Format("2006-01-02"), attempt, err)
	}
	if failed := run(context.Background(), cfg, breviary, target, dates); failed > 0 {
		os.Exit(1)
	}
}

// run processes the dates in order and returns how many failed. A nil target is
// a dry run.
func run(ctx context.Context, cfg config, breviary *util.Breviary, target store, dates []time.Time) int {
	present := map[string]readingsrepo.File{}
	if target != nil {
		var err error
		if present, err = target.List(ctx); err != nil {
			log.Printf("cannot list the present files: %v", err)
			return len(dates)
		}
	}

	var written, skipped, failed, asked int
	for i, date := range dates {
		day := date.Format("2006-01-02")
		prefix := fmt.Sprintf("[%3d/%d] %s ", i+1, len(dates), day)
		file, exists := present[day]
		if exists && !cfg.force {
			skipped++
			log.Printf("%s skipped, already present", prefix)
			continue
		}
		// Only dates that reach iBreviary need the pause.
		if asked > 0 {
			time.Sleep(cfg.delay)
		}
		asked++

		_, text, err := breviary.Fetch(ctx, date)
		switch {
		case err != nil || target == nil:
		case exists:
			err = target.Overwrite(ctx, file, date, text)
		default:
			err = target.Create(ctx, date, text)
		}
		if err != nil {
			failed++
			log.Printf("%s FAILED: %v", prefix, err)
			continue
		}
		written++
		preview := []rune(strings.Join(strings.Fields(text), " "))
		if len(preview) > 90 {
			preview = preview[:90]
		}
		log.Printf("%s OK, %d chars: %s...", prefix, len(text), string(preview))
	}

	log.Printf("done: %d fetched, %d skipped, %d failed", written, skipped, failed)
	return failed
}

// folder is a local copy of the readings repository.
type folder string

func (f folder) List(context.Context) (map[string]readingsrepo.File, error) {
	if err := os.MkdirAll(string(f), 0o755); err != nil {
		return nil, err
	}
	days := map[string]readingsrepo.File{}
	for _, pattern := range []string{"*.md", "*/*/*.md"} {
		matches, err := filepath.Glob(filepath.Join(string(f), pattern))
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			rel, err := filepath.Rel(string(f), match)
			if err != nil {
				return nil, err
			}
			rel = filepath.ToSlash(rel)
			if day, ok := readingsrepo.DayOf(rel); ok {
				days[day] = readingsrepo.File{Path: rel}
			}
		}
	}
	return days, nil
}

func (f folder) Create(ctx context.Context, date time.Time, text string) error {
	return f.Overwrite(ctx, readingsrepo.File{Path: util.OfficeOfReadingsPath(date)}, date, text)
}

func (f folder) Overwrite(_ context.Context, file readingsrepo.File, _ time.Time, text string) error {
	target := filepath.Join(string(f), filepath.FromSlash(file.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, []byte(text), 0o644)
}

func resolveDates(cfg config) ([]time.Time, error) {
	// Default the newest date to yesterday: the daily cron owns today, and
	// iBreviary may not have rolled over to tomorrow yet in every timezone.
	end := time.Now().UTC().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	if cfg.to != "" {
		parsed, err := time.Parse("2006-01-02", cfg.to)
		if err != nil {
			return nil, fmt.Errorf("--to: %w", err)
		}
		end = parsed
	}

	selectors := 0
	for _, set := range []bool{cfg.days > 0, cfg.from != "", cfg.dates != ""} {
		if set {
			selectors++
		}
	}
	switch {
	case selectors > 1:
		return nil, fmt.Errorf("pass only one of --days, --from and --dates")
	case cfg.dates != "":
		var out []time.Time
		for _, value := range strings.Split(cfg.dates, ",") {
			parsed, err := time.Parse("2006-01-02", strings.TrimSpace(value))
			if err != nil {
				return nil, fmt.Errorf("--dates: %w", err)
			}
			out = append(out, parsed)
		}
		return out, nil
	case cfg.days > 0:
		return daysAgoRange(end, cfg.days), nil
	case cfg.from != "":
		start, err := time.Parse("2006-01-02", cfg.from)
		if err != nil {
			return nil, fmt.Errorf("--from: %w", err)
		}
		return dateRange(end, start), nil
	}
	return nil, nil
}
