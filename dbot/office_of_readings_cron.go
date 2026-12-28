package dbot

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/christiansoetanto/tbd-bot/domain"
	"github.com/christiansoetanto/tbd-bot/logv2"
	"github.com/christiansoetanto/tbd-bot/readingsrepo"
	"github.com/christiansoetanto/tbd-bot/util"
)

const (
	// catchUpDays is the catch-up window, today included. It is also the limit
	// for a day that iBreviary does not have: after that nobody asks again.
	catchUpDays = 14
	// catchUpPause is the pause between two days, to be gentle with iBreviary.
	catchUpPause = 5 * time.Second
	// catchUpStartDelay keeps the catch-up out of the start of the bot.
	catchUpStartDelay = 2 * time.Minute
)

// officeOfReadings writes the readings to the readings repository. The daily job
// and the catch-up are the same operation: fill what is missing in the window.
type officeOfReadings struct {
	breviary *util.Breviary
	repo     *readingsrepo.Repo
	pause    time.Duration
	now      func() time.Time
	// mu lets one run work at a time. A second run waits and then lists again,
	// so it sees what the first one wrote.
	mu sync.Mutex
}

func newOfficeOfReadings(ctx context.Context) *officeOfReadings {
	breviary := util.NewBreviary()
	breviary.OnRetry = func(date time.Time, attempt uint, err error) {
		logv2.Debug(ctx, logv2.Warning, err.Error(),
			fmt.Sprintf("office of readings for %s, attempt %d failed", date.Format("2006-01-02"), attempt))
	}
	return &officeOfReadings{
		breviary: breviary,
		repo:     readingsrepo.New(os.Getenv("GITHUBAPITOKEN")),
		pause:    catchUpPause,
		now:      time.Now,
	}
}

// today is the current day in UTC, the timezone of the cron schedule.
func (o *officeOfReadings) today() time.Time {
	return o.now().UTC().Truncate(24 * time.Hour)
}

// catchUp writes each missing day of the window, newest first. fetched holds
// readings that the caller already has, by YYYY-MM-DD. It never changes a day
// that is present, and it does not post to Discord.
func (o *officeOfReadings) catchUp(ctx context.Context, fetched map[string]string) {
	o.mu.Lock()
	defer o.mu.Unlock()

	present, err := o.repo.List(ctx)
	if err != nil {
		logv2.Error(ctx, err)
		return
	}

	today := o.today()
	var missingToday, missingOlder, asked int
	for i := 0; i < catchUpDays; i++ {
		date := today.AddDate(0, 0, -i)
		day := date.Format("2006-01-02")
		if _, ok := present[day]; ok {
			continue
		}
		text, ok := fetched[day]
		if !ok {
			if asked > 0 {
				time.Sleep(o.pause)
			}
			asked++
		}
		if err := o.write(ctx, date, text); err != nil {
			logv2.Error(ctx, err)
			if i == 0 {
				missingToday++
			} else {
				missingOlder++
			}
			continue
		}
		logv2.Debug(ctx, logv2.Info, day, "office of readings written")
	}
	util.SetOfficeOfReadingsMissingDays(missingToday, missingOlder)
}

// write stores one day. An empty text means that it was not fetched yet.
func (o *officeOfReadings) write(ctx context.Context, date time.Time, text string) error {
	if text == "" {
		var err error
		if _, text, err = o.breviary.Fetch(ctx, date); err != nil {
			return err
		}
	}
	return o.repo.Create(ctx, date, text)
}

// officeOfReadingsCronJob posts the reading of today to Discord and then writes
// it, with all other missing days, to the readings repository.
func (u *usecase) officeOfReadingsCronJob(ctx context.Context, o *officeOfReadings) func() {
	return func() {
		util.IncCronExecutions("office_of_readings")
		ctx := logv2.InitFuncContext(logv2.InitRequestContext(ctx))

		today := o.today()
		title, text, err := o.breviary.Fetch(ctx, today)
		fetched := map[string]string{}
		if err != nil {
			logv2.Error(ctx, err, "office of readings not posted to Discord")
		} else {
			fetched[today.Format("2006-01-02")] = text
			u.postOfficeOfReadings(ctx, title, text)
		}
		o.catchUp(ctx, fetched)
	}
}

func (u *usecase) postOfficeOfReadings(ctx context.Context, title, text string) {
	embeds := util.OfficeOfReadingsEmbeds(title, text)
	for _, config := range u.Config.GuildConfig {
		if !config.RegisteredFeature[domain.FeatureKeyOfficeOfReadingsCron] {
			continue
		}
		if _, err := u.Session.ChannelMessageSendEmbeds(config.Channel.OfficeOfReadings, embeds); err != nil {
			util.IncDiscordRESTFailure(err)
			logv2.Error(ctx, err)
		}
	}
}

func officeOfReadingsCatchUpJob(ctx context.Context, o *officeOfReadings) func() {
	return func() {
		util.IncCronExecutions("office_of_readings_catch_up")
		o.catchUp(logv2.InitFuncContext(logv2.InitRequestContext(ctx)), nil)
	}
}
