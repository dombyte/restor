package servicemanager

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dombyte/restor/internal/util"
)

// systemctl is the systemd CLI, looked up in PATH.
const systemctl = "systemctl"

// SystemdSettings configure a Systemd manager.
type SystemdSettings struct {
	// Units are the managed unit names.
	Units []string
	// User selects the user manager (`systemctl --user`).
	User bool
}

// Systemd manages systemd units with systemctl.
type Systemd struct {
	s      SystemdSettings
	runner Runner
	clock  util.Clock
}

// NewSystemd returns a Systemd manager.
func NewSystemd(s SystemdSettings, d Deps) (*Systemd, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	if err := util.RequireAll(ErrMissingDependency,
		util.Requirement{Name: "Units", OK: len(s.Units) > 0},
	); err != nil {
		return nil, err
	}
	return &Systemd{s: s, runner: d.Runner, clock: d.Clock}, nil
}

// LockKeys returns one key per unit, sorted, so jobs that share only some units still
// exclude each other: "systemd:<unit>", or "systemd-user:<unit>" for the user manager,
// whose units are not the system's.
func (s *Systemd) LockKeys() []string {
	prefix := "systemd:"
	if s.s.User {
		prefix = "systemd-user:"
	}
	keys := make([]string, 0, len(s.s.Units))
	for _, u := range s.s.Units {
		keys = append(keys, prefix+fullUnitName(u))
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// fullUnitName appends ".service" to a name without a unit type, as systemctl does, so
// that both spellings of a unit take the same lock.
func fullUnitName(unit string) string {
	switch filepath.Ext(unit) {
	case ".service", ".socket", ".device", ".mount", ".automount", ".swap", ".target",
		".path", ".timer", ".slice", ".scope":
		return unit
	default:
		return unit + ".service"
	}
}

// Running returns the units among requested (all units when it is empty) that are up
// (active, activating, reloading, …). A requested name that is not a configured unit is
// an error: falling back to all units would stop more than asked.
func (s *Systemd) Running(ctx context.Context, requested []string) ([]string, error) {
	units, err := s.All(ctx, requested)
	if err != nil {
		return nil, err
	}
	states, err := s.states(ctx, units)
	if err != nil {
		return nil, err
	}
	var up []string
	for i, u := range units {
		if isUp(states[i]) {
			up = append(up, u)
		}
	}
	if len(up) == len(units) {
		return up, nil
	}
	return up, s.checkExist(ctx, units)
}

// checkExist fails when systemd does not know one of units: is-active reports it as
// inactive, so a misspelled name would leave the real unit running during the backup.
func (s *Systemd) checkExist(ctx context.Context, units []string) error {
	loads, err := s.show(ctx, "LoadState", units)
	if err != nil {
		return fmt.Errorf("servicemanager: load state of %s: %w", unitList(units), err)
	}
	for i, load := range loads {
		if load == "not-found" {
			return fmt.Errorf("servicemanager: %w: %q", errUnitNotFound, units[i])
		}
	}
	return nil
}

// All returns a copy of requested, or all units when it is empty, whether up or not. A
// requested name that is not a configured unit is an error.
func (s *Systemd) All(_ context.Context, requested []string) ([]string, error) {
	units := s.s.Units
	if len(requested) > 0 {
		units = requested
	}
	for _, u := range units {
		if !slices.Contains(s.s.Units, u) {
			return nil, fmt.Errorf("servicemanager: %w: %q", errUnknownUnit, u)
		}
	}
	return slices.Clone(units), nil
}

// Stop runs `systemctl stop <units>` and waits until none of them is active. It returns
// false when some are still active after timeout.
func (s *Systemd) Stop(ctx context.Context, units []string, timeout time.Duration) (bool, error) {
	if len(units) == 0 {
		return true, nil
	}
	deadline := s.clock.Now().Add(timeout)
	cmdCtx, cancel := commandContext(ctx, timeout)
	defer cancel()
	// systemctl reports these on stderr, which the runner's error carries.
	if _, err := s.run(cmdCtx, append([]string{"stop"}, units...)...); err != nil &&
		!strings.Contains(err.Error(), "not running") &&
		!strings.Contains(err.Error(), "not loaded") {
		return false, fmt.Errorf("servicemanager: stop %s: %w", unitList(units), err)
	}
	return waitUntil(ctx, s.clock, deadline, func(ctx context.Context) (bool, error) {
		states, err := s.states(ctx, units)
		return err == nil && !slices.ContainsFunc(states, isUp), err
	})
}

// Start runs `systemctl start <units>` and waits until all of them are active, or, for a
// Type=oneshot unit, inactive: `systemctl start` waits until a oneshot unit has run and
// fails when it failed, so inactive means it ran (unless it sets RemainAfterExit=yes,
// then it is active). It returns false when some are not started after timeout, and an
// error wrapping errStartFailed as soon as one is failed: waiting would not bring it back.
// They must be started at two polls in a row (see confirmed), so that a Type=simple unit
// that crashes at once is caught.
func (s *Systemd) Start(ctx context.Context, units []string, timeout time.Duration) (bool, error) {
	if len(units) == 0 {
		return true, nil
	}
	deadline := s.clock.Now().Add(timeout)
	cmdCtx, cancel := commandContext(ctx, timeout)
	defer cancel()
	if _, err := s.run(cmdCtx, append([]string{"start"}, units...)...); err != nil {
		return false, fmt.Errorf("servicemanager: start %s: %w", unitList(units), err)
	}
	var oneshot []bool // looked up once, when a unit is inactive
	stable := confirmed()
	return waitUntil(ctx, s.clock, deadline, func(ctx context.Context) (bool, error) {
		states, err := s.states(ctx, units)
		if err != nil {
			return false, err
		}
		if failed := failedUnits(units, states); len(failed) > 0 {
			return false, fmt.Errorf("servicemanager: start %s: %w: %s", unitList(units),
				errStartFailed, unitList(failed))
		}
		if oneshot == nil && slices.Contains(states, "inactive") {
			oneshot = s.oneshots(ctx, units)
		}
		return stable(started(states, oneshot)), nil
	})
}

// failedUnits returns the units whose state is failed.
func failedUnits(units, states []string) []string {
	var failed []string
	for i, st := range states {
		if st == "failed" {
			failed = append(failed, units[i])
		}
	}
	return failed
}

// started reports whether every unit is active, or inactive and a oneshot unit.
func started(states []string, oneshot []bool) bool {
	for i, st := range states {
		if st != "active" && (st != "inactive" || i >= len(oneshot) || !oneshot[i]) {
			return false
		}
	}
	return true
}

// oneshots reports for each unit whether it is a Type=oneshot unit. When the query fails,
// no unit counts as oneshot: Start then waits for active, as before, and reports a
// timeout instead of a started unit.
func (s *Systemd) oneshots(ctx context.Context, units []string) []bool {
	oneshot := make([]bool, len(units))
	types, err := s.show(ctx, "Type", units)
	if err != nil {
		return oneshot
	}
	for i, t := range types {
		oneshot[i] = t == "oneshot"
	}
	return oneshot
}

// show runs `systemctl show --property=<property> <units>`, which prints one
// "<property>=…" block per unit, in order, and returns the values.
func (s *Systemd) show(ctx context.Context, property string, units []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	out, err := s.run(ctx, append([]string{"show", "--property=" + property}, units...)...)
	if err != nil {
		return nil, err
	}
	blocks := strings.Split(strings.TrimSpace(string(out)), "\n\n")
	if len(blocks) != len(units) {
		return nil, fmt.Errorf("%w: %q", errUnexpectedOutput, out)
	}
	for i, b := range blocks {
		blocks[i] = strings.TrimPrefix(strings.TrimSpace(b), property+"=")
	}
	return blocks, nil
}

// states runs `systemctl is-active <units>`, which prints one state per unit in order
// (active, inactive, failed, activating, …) and exits non-zero when any unit is not
// active.
func (s *Systemd) states(ctx context.Context, units []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	out, err := s.run(ctx, append([]string{"is-active"}, units...)...)
	states := strings.Fields(string(out))
	if len(states) != len(units) {
		if err == nil {
			err = fmt.Errorf("%w: %q", errUnexpectedOutput, out)
		}
		return nil, fmt.Errorf("servicemanager: status of %s: %w", unitList(units), err)
	}
	return states, nil
}

// isUp reports whether a unit state means the unit is still (or already) running.
func isUp(state string) bool {
	switch state {
	case "active", "activating", "deactivating", "reloading", "refreshing":
		return true
	default:
		return false
	}
}

// unitList names units in errors.
func unitList(units []string) string { return strings.Join(units, ",") }

func (s *Systemd) run(ctx context.Context, args ...string) ([]byte, error) {
	if s.s.User {
		args = append([]string{"--user"}, args...)
	}
	return s.runner.Run(ctx, systemctl, args...)
}
