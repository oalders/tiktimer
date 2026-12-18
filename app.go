package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type Timer struct {
	Name        string        `json:"name"`
	Accumulated time.Duration `json:"accumulated"`
	// PauseOnSleep also stops this timer while just the display sleeps, so
	// away-from-desk time is not counted; system sleep stops every timer.
	PauseOnSleep bool `json:"pauseOnSleep,omitempty"`
	// LastRun is when time last accrued on this timer. Log & Reset dates a row
	// with it when all the time is from before today's work day, and the Today
	// summary leaves such leftover time out. Zero (older save files) means
	// today.
	LastRun time.Time `json:"lastRun,omitzero"`
	// Color names the projectPalette entry for this timer in the Today
	// summary. Empty means the color its position gives it.
	Color string `json:"color,omitempty"`
	// ExcludeFromToday leaves this timer's time out of the Today, Yesterday
	// and This Week totals; it still appears in the Today rows and bar.
	ExcludeFromToday bool `json:"excludeFromToday,omitempty"`
}

type DisplayMode string

const (
	DisplayText     DisplayMode = "text"
	DisplayOdometer DisplayMode = "odometer"
)

type App struct {
	mu       sync.Mutex
	timers   []*Timer
	active   int  // index of active timer, -1 if none
	running  bool // whether the active timer is ticking
	lastTick time.Time
	display  DisplayMode
	logPath  string // CSV destination; empty means the iCloud default
	// logRepo is a git clone holding every machine's CSV, synced by syncLoop;
	// it wins over logPath. Settings changes it at runtime, so read under mu.
	logRepo string
	// syncErr is the last sync cycle's error; empty after a success.
	syncErr string
	// syncKick asks syncLoop for a cycle; its buffer of one merges kicks.
	syncKick chan struct{}
	// dailyTarget is the Today summary's goal; 0 means defaultDailyTarget.
	dailyTarget time.Duration
	home        string // base dir for the state file; empty means the OS home dir
	saveWG      sync.WaitGroup
	// saveMu orders snapshot+rename so an older async save can't land last.
	saveMu sync.Mutex
	// autoPaused records that pauseForSleep stopped the timer, so resumeAfterWake
	// knows to restart it (and leaves a user-stopped timer alone).
	autoPaused bool
}

type saveData struct {
	Timers  []Timer     `json:"timers"`
	Active  int         `json:"active"`
	Display DisplayMode `json:"display,omitempty"`
	LogPath string      `json:"logPath,omitempty"`
	LogRepo string      `json:"logRepo,omitempty"`
	// DailyTargetHours is the Today summary's goal in hours; 0 means 8.
	DailyTargetHours float64 `json:"dailyTargetHours,omitempty"`
	// Running is true when the active timer was running, or auto-paused for
	// sleep so quitting before wake doesn't lose it.
	Running bool `json:"running,omitempty"`
}

func newApp() *App {
	return &App{active: -1, display: DisplayText, syncKick: make(chan struct{}, 1)}
}

func (a *App) savePath() string {
	home := a.home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".tiktimer.json")
}

func (a *App) save() {
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	a.mu.Lock()
	data := saveData{Active: a.active, Display: a.display, LogPath: a.logPath, LogRepo: a.logRepo, DailyTargetHours: a.dailyTarget.Hours(), Running: a.running || a.autoPaused}
	for _, t := range a.timers {
		data.Timers = append(data.Timers, *t)
	}
	a.mu.Unlock()

	b, _ := json.MarshalIndent(data, "", "  ")
	path := a.savePath()
	// Write a temp file and rename it over the save file so a crash mid-save
	// never leaves a truncated file behind.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tiktimer-*.json")
	if err != nil {
		return
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
}

// saveAsync persists state off the caller's goroutine so UI click handlers do
// not block on disk I/O. The WaitGroup lets tests await in-flight saves before
// their temp dirs are torn down.
func (a *App) saveAsync() {
	a.saveWG.Add(1)
	go func() {
		defer a.saveWG.Done()
		a.save()
	}()
}

func (a *App) load() {
	b, err := os.ReadFile(a.savePath())
	if err != nil {
		a.timers = []*Timer{
			{Name: "Job 1"},
			{Name: "Job 2"},
		}
		return
	}
	var data saveData
	if err := json.Unmarshal(b, &data); err != nil {
		return
	}
	for i := range data.Timers {
		a.timers = append(a.timers, &data.Timers[i])
	}
	a.active = data.Active
	// A timer left running on an earlier work day loads stopped so its time
	// stays dated to that day; time spent closed never counts.
	now := time.Now()
	if data.Running && a.active >= 0 && a.active < len(a.timers) && !workedBeforeToday(a.timers[a.active].LastRun, now) {
		a.running = true
		a.lastTick = now
	}
	if data.Display != "" {
		a.display = data.Display
	}
	a.logPath = data.LogPath
	a.logRepo = data.LogRepo
	// The save file can be hand-edited; an out-of-range target falls back to
	// the default rather than skewing the Today summary.
	if h := data.DailyTargetHours; h > 0 && h <= 24 {
		a.dailyTarget = time.Duration(h * float64(time.Hour)).Round(time.Minute)
	}
}

// shutdown banks the active timer's elapsed time and saves its run state so the
// next launch resumes it.
func (a *App) shutdown() {
	a.mu.Lock()
	a.flushActive()
	a.mu.Unlock()
	a.save()
}

func formatDuration(d time.Duration, showTenths bool) string {
	d = d.Truncate(100 * time.Millisecond)
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	t := int(d.Milliseconds()/100) % 10
	if h > 0 {
		if showTenths {
			return fmt.Sprintf("%d:%02d:%02d.%d", h, m, s, t)
		}
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	if showTenths {
		return fmt.Sprintf("%02d:%02d.%d", m, s, t)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

const (
	dotRunning = "🟢" // active timer is ticking
	dotPaused  = "⚪" // a timer is selected but stopped
)

// statusDot returns the colored menu-bar indicator for the active timer's run
// state, so the running/paused state is legible at a glance without reading the
// changing digits.
func statusDot(running bool) string {
	if running {
		return dotRunning
	}
	return dotPaused
}

const (
	// Distinct start/stop cues so an accidental toggle is audible even when the
	// menu bar is not being watched. Tink is a bright, high "on"; Bottle is a
	// muted, lower "off".
	soundStart = "/System/Library/Sounds/Tink.aiff"
	soundStop  = "/System/Library/Sounds/Bottle.aiff"
)

// soundForRunning returns the system sound to play for a run-state transition:
// the start cue when the timer just began running, the stop cue otherwise.
func soundForRunning(running bool) string {
	if running {
		return soundStart
	}
	return soundStop
}

// toggleItemText labels the menu item that starts or stops the active timer,
// with the Option+click shortcut that does the same from the menu bar.
func toggleItemText(name string, running bool) string {
	verb := "Start"
	if running {
		verb = "Stop"
	}
	return fmt.Sprintf("%s %s    ⌥-click", verb, name)
}

// flushActive saves elapsed time into the active timer. Caller must hold a.mu.
func (a *App) flushActive() {
	if a.running && a.active >= 0 && a.active < len(a.timers) {
		now := time.Now()
		t := a.timers[a.active]
		t.Accumulated += now.Sub(a.lastTick)
		t.LastRun = now
		a.lastTick = now
	}
}

// toggleActive starts or stops the active timer. It returns the resulting run
// state and ok=false when there is no active timer to toggle, so the caller can
// play the matching start/stop cue only when a real transition happened.
func (a *App) toggleActive() (running, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.active < 0 || a.active >= len(a.timers) {
		return false, false
	}

	if a.running {
		a.flushActive()
		a.running = false
	} else {
		a.lastTick = time.Now()
		a.running = true
	}
	a.autoPaused = false // an explicit toggle overrides an auto-pause

	a.saveAsync()
	return a.running, true
}

// pauseForSleep stops the active timer on system sleep (system true), so
// maintenance wakes add no time, and on screen sleep only if it opted in via
// PauseOnSleep. The stop is flagged autoPaused so resumeAfterWake can restart
// it. It is idempotent: a screen-sleep followed by a system-sleep notification
// pauses only once.
func (a *App) pauseForSleep(system bool) {
	a.mu.Lock()
	if a.running && a.active >= 0 && a.active < len(a.timers) && (system || a.timers[a.active].PauseOnSleep) {
		a.flushActive()
		a.running = false
		a.autoPaused = true
	}
	a.mu.Unlock()

	a.saveAsync()
}

// resumeAfterWake restarts a timer that pauseForSleep stopped. A timer the user
// stopped themselves (autoPaused false) stays stopped. It is idempotent across
// the screen-wake and system-wake notifications.
func (a *App) resumeAfterWake() {
	a.mu.Lock()
	resumed := false
	if a.autoPaused && a.active >= 0 && a.active < len(a.timers) {
		a.lastTick = time.Now()
		a.running = true
		resumed = true
	}
	a.autoPaused = false
	a.mu.Unlock()

	if resumed {
		a.saveAsync()
	}
}

// togglePauseOnSleep flips a timer's PauseOnSleep opt-in. Identified by pointer,
// matching the other snapshot mutators.
func (a *App) togglePauseOnSleep(target *Timer) {
	a.updateTimer(target, func(t *Timer) { t.PauseOnSleep = !t.PauseOnSleep })
}

// toggleExcludeFromToday flips whether a timer counts toward the totals.
func (a *App) toggleExcludeFromToday(target *Timer) {
	a.updateTimer(target, func(t *Timer) { t.ExcludeFromToday = !t.ExcludeFromToday })
}

// setColor sets a timer's palette color by name; "" returns it to the color
// its position gives it.
func (a *App) setColor(target *Timer, name string) {
	a.updateTimer(target, func(t *Timer) { t.Color = name })
}

func (a *App) switchTo(index int) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if index == a.active {
		// Toggle start/stop
		if a.running {
			a.flushActive()
			a.running = false
		} else {
			a.lastTick = time.Now()
			a.running = true
		}
	} else {
		// Switch timers: pause current, select new (paused)
		a.flushActive()
		a.running = false
		a.active = index
	}
	a.autoPaused = false // an explicit action overrides an auto-pause

	a.saveAsync()
}

func (a *App) addTimer(name string) {
	a.mu.Lock()
	a.timers = append(a.timers, &Timer{Name: name})
	a.mu.Unlock()

	a.saveAsync()
}

// confirmRemove asks before removing a timer, since its unlogged time cannot
// be recovered; a timer with under a second on it is removed without asking.
func (a *App) confirmRemove(target *Timer, ask func(name string, elapsed time.Duration) bool) {
	name, elapsed, ok := a.elapsedOf(target)
	if !ok {
		return
	}
	if elapsed >= time.Second && !ask(name, elapsed) {
		return
	}
	a.removeTimer(target)
}

// removeTimer deletes target if it still exists, identifying it by pointer
// because the confirmation modal is open while indices can shift.
func (a *App) removeTimer(target *Timer) {
	a.mu.Lock()
	defer a.mu.Unlock()

	index := slices.Index(a.timers, target)
	if index < 0 {
		return
	}

	a.timers = append(a.timers[:index], a.timers[index+1:]...)

	if index == a.active {
		a.active = -1
		a.running = false
	} else if index < a.active {
		a.active--
	}

	a.saveAsync()
}

// rename sets target's name if it still exists.
func (a *App) rename(target *Timer, name string) {
	a.updateTimer(target, func(t *Timer) { t.Name = name })
}

// updateTimer applies change to target under the mutex if it still exists,
// then saves. Like the other snapshot mutators it identifies the timer by
// pointer rather than index, so a concurrent switchTo/removeTimer while a
// modal is open cannot cause the wrong timer to be changed.
func (a *App) updateTimer(target *Timer, change func(*Timer)) {
	a.mu.Lock()
	for _, t := range a.timers {
		if t == target {
			change(t)
			break
		}
	}
	a.mu.Unlock()

	a.saveAsync()
}

func (a *App) toggleDisplay() {
	a.mu.Lock()
	if a.display == DisplayOdometer {
		a.display = DisplayText
	} else {
		a.display = DisplayOdometer
	}
	a.mu.Unlock()

	a.saveAsync()
}

// timerSnapshot is a copy of one timer's current elapsed time, taken while the
// mutex was held, so the UI can prompt the user without holding the lock.
type timerSnapshot struct {
	ptr     *Timer
	name    string
	elapsed time.Duration
	lastRun time.Time
}

// snapshotTimer returns a snapshot of target's elapsed time, including any
// time accrued since the last tick if it is the running timer. ok is false if
// target no longer exists. Identified by pointer, so it works on any timer,
// not only the active one.
func (a *App) snapshotTimer(target *Timer) (snap timerSnapshot, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for i, t := range a.timers {
		if t != target {
			continue
		}
		snap = timerSnapshot{ptr: t, name: t.Name, elapsed: t.Accumulated, lastRun: t.LastRun}
		if i == a.active && a.running {
			snap.elapsed += time.Since(a.lastTick)
			snap.lastRun = time.Now()
		}
		return snap, true
	}
	return timerSnapshot{}, false
}

// resetLogged takes the snapshotted (now logged) time off its timer. Time the
// timer gained since the snapshot, while the Log & Reset dialog was open, stays
// on it, and the active and running state is untouched. It reports false if
// the timer was removed meanwhile.
func (a *App) resetLogged(snap timerSnapshot) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	for i, t := range a.timers {
		if t != snap.ptr {
			continue
		}
		if i == a.active && a.running {
			a.flushActive()
		}
		t.Accumulated = max(t.Accumulated-snap.elapsed, 0)
		return true
	}
	return false
}

// elapsedOf returns target's current elapsed time, accounting for live ticking
// if it is the active running timer. ok is false if target no longer exists.
func (a *App) elapsedOf(target *Timer) (name string, elapsed time.Duration, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for i, t := range a.timers {
		if t == target {
			elapsed = t.Accumulated
			if i == a.active && a.running {
				elapsed += time.Since(a.lastTick)
			}
			return t.Name, elapsed, true
		}
	}
	return "", 0, false
}

// setElapsed sets target's accumulated time if it still exists. If target is
// the active running timer, lastTick is reset so ticking continues from the new
// base without double-counting.
func (a *App) setElapsed(target *Timer, d time.Duration) {
	a.mu.Lock()
	for i, t := range a.timers {
		if t == target {
			if d > t.Accumulated {
				t.LastRun = time.Now() // time added by hand counts as worked now
			}
			t.Accumulated = d
			if i == a.active && a.running {
				a.lastTick = time.Now()
			}
			break
		}
	}
	a.mu.Unlock()

	a.saveAsync()
}

// targetLocked returns the daily target, applying the default. Callers hold
// a.mu.
func (a *App) targetLocked() time.Duration {
	if a.dailyTarget <= 0 {
		return defaultDailyTarget
	}
	return a.dailyTarget
}

// dailyTargetValue returns the daily target, applying the default.
func (a *App) dailyTargetValue() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.targetLocked()
}

// setDailyTarget stores a new daily target and persists it.
func (a *App) setDailyTarget(d time.Duration) {
	a.mu.Lock()
	a.dailyTarget = d
	a.mu.Unlock()
	a.saveAsync()
}

// setLogRepo stores the sync repo ("" stops syncing), drops the old repo's
// sync error, and syncs a newly set repo right away.
func (a *App) setLogRepo(repo string) {
	a.mu.Lock()
	a.logRepo = repo
	a.syncErr = ""
	a.mu.Unlock()
	a.saveAsync()
	if repo != "" {
		a.kickSync()
	}
}

// todaySnapshot copies what the summary needs from app state, so the log
// files can be read without holding the mutex: every timer's unlogged time
// (including in-flight time for the running timer) and the work day it counts
// on, where the logs live, whether the last sync failed, and the daily
// target. now is the caller's, so the days here match the ones the caller
// buckets the logs into.
func (a *App) todaySnapshot(now time.Time) (timers []timerTime, dest logDest, syncErr string, target time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	today, _ := dayBounds(now)
	for i, t := range a.timers {
		acc := t.Accumulated
		day := today
		if i == a.active && a.running {
			acc += now.Sub(a.lastTick)
		} else if workedBeforeToday(t.LastRun, now) {
			// Leftover from an earlier day counts on the day Log & Reset dates it.
			day, _ = dayBounds(t.LastRun.In(now.Location()))
		}
		timers = append(timers, timerTime{Name: t.Name, Elapsed: acc, Color: t.Color, Excluded: t.ExcludeFromToday, Day: day})
	}
	return timers, logDest{a.logPath, a.logRepo}, a.syncErr, a.targetLocked()
}

// logDest returns where the logs live.
func (a *App) logDest() logDest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return logDest{a.logPath, a.logRepo}
}

// logDirReady reports an error when the log destination is not usable. A sync
// repo, or iCloud Drive for the default path, must already exist, since
// otherwise MkdirAll would create a plain local folder that never syncs.
func logDirReady(d logDest) error {
	dir := defaultLogDir()
	switch {
	case d.repo != "":
		dir = d.repo
	case d.path != "":
		return nil
	}
	_, err := os.Stat(dir)
	return err
}

// logSuccessMessage builds the confirmation text shown after a row is written.
func logSuccessMessage(durStr, hoursStr, name, path string) string {
	return fmt.Sprintf("Logged %s (%s) for %q to:\n\n%s", durStr, hoursStr, name, path)
}

// copyPathMessage builds the text shown by the Copy Log File Path item. The
// path is always included so the user can copy it by hand if pbcopy failed.
func copyPathMessage(path string, copyErr error) string {
	if copyErr != nil {
		return fmt.Sprintf("%s\n\n(Could not copy to clipboard: %v)", path, copyErr)
	}
	return fmt.Sprintf("%s\n\nCopied to clipboard.", path)
}

// copyToClipboard writes s to the macOS clipboard via pbcopy.
func copyToClipboard(s string) error {
	c := exec.Command("pbcopy")
	c.Stdin = strings.NewReader(s)
	return c.Run()
}
