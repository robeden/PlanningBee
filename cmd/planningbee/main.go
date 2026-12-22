// Command planningbee keeps ecobee SmartBuildings thermostat schedules in step
// with room bookings in Planning Center Calendar. See README.md.
//
// By default it only logs the changes it would make. --not-dry names the
// thermostats it may actually change.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the container image has no zoneinfo

	"github.com/robeden/planningbee/internal/config"
	"github.com/robeden/planningbee/internal/ecobee"
	"github.com/robeden/planningbee/internal/notify"
	"github.com/robeden/planningbee/internal/passcode"
	"github.com/robeden/planningbee/internal/pco"
	"github.com/robeden/planningbee/internal/rooms"
	"github.com/robeden/planningbee/internal/syncer"
)

// Syncs run on the hour from FirstHour through LastHour, local time.
const (
	FirstHour = 8
	LastHour  = 20
)

// After a sync that changed schedules, another follows once ecobee's polling
// guidance allows, to check that the changes stuck and resend any that didn't;
// at most MaxFollowUps in a row.
const MaxFollowUps = 3

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// listFlag collects comma-separated values from one or more uses of a flag.
type listFlag []string

func (l *listFlag) String() string { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error {
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			*l = append(*l, s)
		}
	}
	return nil
}

func main() {
	var notDry listFlag
	flag.Var(&notDry, "not-dry", `thermostats to actually change, by name, comma-separated ("all" for every managed one); others are dry runs`)
	once := flag.Bool("once", false, "sync once now and exit")
	printPlan := flag.Bool("print-plan", false, "log each thermostat's whole planned week")
	debug := flag.Bool("debug", false, "debug logging")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := run(logger, notDry, *once, *printPlan); err != nil {
		logger.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, notDry []string, once, printPlan bool) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	file, err := rooms.Load(cfg.RoomsFile)
	if err != nil {
		return fmt.Errorf("rooms file: %w", err)
	}
	live, err := liveSet(notDry, file.Managed())
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var pcoOpts []pco.Option
	if cfg.PCOBaseURL != "" {
		pcoOpts = append(pcoOpts, pco.WithBaseURL(cfg.PCOBaseURL))
	}
	ecoOpts := []ecobee.Option{ecobee.WithLogger(logger)}
	if cfg.EcobeeBaseURL != "" {
		ecoOpts = append(ecoOpts, ecobee.WithBaseURL(cfg.EcobeeBaseURL))
	}
	if cfg.TokenFile != "" {
		ecoOpts = append(ecoOpts, ecobee.WithTokenFile(cfg.TokenFile))
	}
	eco := &gate{Client: ecobee.NewClient(cfg.EcobeeClientID, cfg.EcobeeSecret, ecoOpts...), live: live}

	s := &syncer.Syncer{
		Calendar:    pco.NewClient(cfg.PCOAppID, cfg.PCOSecret, pcoOpts...),
		Thermostats: eco,
		Rooms:       file,
		Location:    cfg.Location,
		Logger:      logger,
		Live:        func(name string) bool { return live[name] },
		PrintPlan:   printPlan,
	}
	reporter := &notify.Reporter{
		HealthcheckURL:  cfg.HealthcheckURL,
		PushoverToken:   cfg.PushoverToken,
		PushoverUser:    cfg.PushoverUser,
		PushoverVerbose: cfg.PushoverVerbose,
		Logger:          logger,
	}

	// Passcode locking needs the passcode, and a tag or weekly default using it.
	var locks *passcode.Controller
	switch {
	case cfg.ThermostatPasscode != "" && file.UsesPasscode():
		locks = &passcode.Controller{
			API: eco, Passcode: cfg.ThermostatPasscode, Tag: file.PasscodeEnableTag,
			Rooms: file, Location: cfg.Location, Logger: logger,
			Live:  func(name string) bool { return live[name] },
			Alert: reporter.Alert,
		}
	case cfg.ThermostatPasscode != "":
		logger.Info("passcode locking off: the rooms file has no passcode_enable_tag, nor a weekly default with passcode_lock")
	case file.UsesPasscode():
		logger.Info("passcode locking off: THERMOSTAT_PASSCODE is not set")
	}

	logger.Info("starting", "version", version, "timezone", cfg.Location.String(),
		"rooms", len(file.Rooms), "managed", file.Managed(), "live", keys(live),
		"weekly_defaults", len(file.WeeklyDefaults),
		"passcode_locking", locks != nil, "passcode_tag", map[bool]string{true: file.PasscodeEnableTag}[locks != nil])

	// syncOnce returns the number of schedule changes written.
	syncOnce := func(followUp bool) int {
		start := time.Now()
		if locks != nil {
			// Locks due now shouldn't wait for the schedule writes.
			locks.Tick(ctx, start)
		}
		res, err := s.Run(ctx, start)
		if ctx.Err() != nil {
			return 0
		}
		if locks != nil {
			locks.Update(res.ThermostatIDs, res.Bookings)
			err = errors.Join(err, locks.Check(ctx, time.Now()))
			if ctx.Err() != nil {
				return 0
			}
		}
		attrs := []any{"thermostats", res.Thermostats, "changes", res.Changes, "written", res.Written, "follow_up", followUp,
			"took", time.Since(start).Round(time.Millisecond).String()}
		if err != nil {
			logger.Error("sync failed", append(attrs, "err", err)...)
		} else {
			logger.Info("sync done", attrs...)
		}
		would := res.WouldApply
		if followUp {
			would = nil // already reported by the sync it follows
		}
		reporter.Report(ctx, err, syncer.SummarizeLines(res.Applied), syncer.SummarizeLines(would))
		return res.Written
	}

	if once {
		syncOnce(false)
		return nil
	}
	followUps := 0 // in a row, since the last startup or hourly sync
	var followUp time.Time
	runSync := func(isFollowUp bool) {
		written := syncOnce(isFollowUp)
		followUp = followUpAt(time.Now().In(cfg.Location), written, followUps)
		if !followUp.IsZero() {
			logger.Info("will check that changes stuck", "at", followUp.Format(time.RFC3339))
		}
	}
	runSync(false) // at startup, whatever the hour
	var logged time.Time
	for {
		now := time.Now()
		next := nextRun(now.In(cfg.Location))
		if !next.Equal(logged) {
			logger.Info("next sync", "at", next.Format(time.RFC3339))
			logged = next
		}
		wake := next
		if !followUp.IsZero() && followUp.Before(wake) {
			wake = followUp
		}
		// Wake earlier for a passcode lock, unlock or retry.
		if locks != nil {
			if t := locks.Next(now); !t.IsZero() && t.Before(wake) {
				wake = t
			}
		}
		t := time.NewTimer(time.Until(wake))
		select {
		case <-ctx.Done():
			t.Stop()
			logger.Info("stopped")
			return nil
		case <-t.C:
		}
		if !time.Now().Before(next) {
			followUps = 0
			runSync(false)
		} else if !followUp.IsZero() && !time.Now().Before(followUp) {
			followUps++
			runSync(true)
		} else if locks != nil {
			locks.Tick(ctx, time.Now())
		}
	}
}

// followUpAt returns when to check on a sync that ended at now, having written
// this many schedule changes, after done follow-ups in a row. Zero means not to:
// nothing was written, enough were done, or the next hourly sync is too close
// to fit one in, and will do the check itself.
func followUpAt(now time.Time, written, done int) time.Time {
	at := now.Add(ecobee.PollInterval)
	if written == 0 || done >= MaxFollowUps || at.Add(ecobee.PollInterval).After(nextRun(now)) {
		return time.Time{}
	}
	return at
}

// nextRun returns the next top of an hour in [FirstHour, LastHour] after now.
func nextRun(now time.Time) time.Time {
	y, m, d := now.Date()
	for h := now.Hour() + 1; ; h++ {
		t := time.Date(y, m, d, h, 0, 0, 0, now.Location())
		if t.After(now) && t.Hour() >= FirstHour && t.Hour() <= LastHour {
			return t
		}
	}
}

// liveSet checks the --not-dry names against the managed thermostats.
func liveSet(names, managed []string) (map[string]bool, error) {
	live := map[string]bool{}
	for _, n := range names {
		if strings.EqualFold(n, "all") {
			for _, m := range managed {
				live[m] = true
			}
			continue
		}
		if !slices.Contains(managed, n) {
			return nil, fmt.Errorf("--not-dry: %q isn't a thermostat in the rooms file (have %s)", n, strings.Join(managed, ", "))
		}
		live[n] = true
	}
	return live, nil
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// gate allows ecobee writes (schedules and passcodes) only to thermostats
// named with --not-dry, by
// mapping names to IDs as the thermostat list is read. It is a second
// check, behind the syncer's own dry-run handling.
type gate struct {
	*ecobee.Client
	live map[string]bool
}

func (g *gate) Thermostats(ctx context.Context) ([]ecobee.Thermostat, error) {
	ts, err := g.Client.Thermostats(ctx)
	for _, t := range ts {
		if g.live[t.Name] {
			g.Client.AllowWrites(t.ID)
		}
	}
	return ts, err
}
