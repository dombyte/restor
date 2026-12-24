// Package app is the composition root: it loads the configuration, builds every
// component with its concrete dependencies and runs one backup cycle. It is the only
// package that imports config and names concrete types.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rs/zerolog"

	"github.com/dombyte/restor/internal/backup"
	"github.com/dombyte/restor/internal/command"
	"github.com/dombyte/restor/internal/config"
	"github.com/dombyte/restor/internal/lock"
	"github.com/dombyte/restor/internal/restic"
	"github.com/dombyte/restor/internal/servicemanager"
	"github.com/dombyte/restor/internal/state"
	"github.com/dombyte/restor/internal/util"
)

const (
	// columnPadding separates the columns of Describe.
	columnPadding = 2
)

// envFileOthersMask are the permission bits that let group or others access the env file.
const envFileOthersMask os.FileMode = 0o077

var (
	// ErrUnknownType is returned by CreateServiceManager for an unknown job type.
	ErrUnknownType = errors.New("app: unknown job type")
	// ErrResticVersion is returned by Run when restic is older than the oldest release
	// restor supports.
	ErrResticVersion = errors.New("app: restic is too old")
	// ErrNoJobs is returned by Run for a configuration without jobs: it is valid for the
	// commands that only need the repository, but has nothing to back up.
	ErrNoJobs = errors.New("app: no jobs configured")
	// ErrRestoreTarget is returned by Restore unless exactly one of Target and InPlace is
	// set: restor never picks where a restore writes.
	ErrRestoreTarget = errors.New("app: restore needs either --target <dir> or --in-place")
	// ErrNoHostname is returned by New when the system has no host name and
	// repository.host is not set: forget must select this host's snapshots only.
	ErrNoHostname = errors.New("app: cannot determine the host name")
)

// Options are the inputs of New.
type Options struct {
	// ConfigPath is the configuration file.
	ConfigPath string
	// Jobs selects the jobs to run; empty runs all.
	Jobs []string
	// Getenv resolves ${VAR} references in the configuration.
	Getenv func(string) string
	// Environ is the process environment the external programs inherit.
	Environ []string
	// Log is the root logger.
	Log zerolog.Logger
	// Hostname returns the host name of the snapshots when repository.host is not set.
	Hostname func() (string, error)
	// DryRun makes Run report what it would stop and back up, without changing anything.
	DryRun bool
	// SkipPrune and SkipCheck leave out prune, or check, in Run and Maintain.
	SkipPrune, SkipCheck bool
}

// App is one wired backup run.
type App struct {
	opts         Options
	plan         *config.Plan
	manager      *backup.Manager
	restic       *restic.Client
	resticRunner *command.Runner
	log          zerolog.Logger
}

// New loads the configuration and wires all components; it starts nothing.
func New(o Options) (*App, error) {
	plan, err := config.Load(o.ConfigPath, o.Getenv)
	if err != nil {
		return nil, err
	}
	if plan, err = plan.Select(o.Jobs); err != nil {
		return nil, err
	}
	host, err := hostName(plan.Repository, o.Hostname)
	if err != nil {
		return nil, err
	}
	resticEnv := resticEnv(o.Environ, plan.Repository)
	warnConfig(o.Log, plan, resticEnv)
	warnMissingBinaries(o.Log, plan.Jobs, exec.LookPath)

	resticRunner := command.New(resticEnv, component(o.Log, "restic"))
	resticClient, err := restic.New(resticSettings(plan.Repository, host),
		restic.Deps{Runner: resticRunner, Log: component(o.Log, "restic")})
	if err != nil {
		return nil, err
	}
	locks := lockDir(o.Getenv)
	manager, err := createManager(plan, o, managerDeps{
		runner: command.New(o.Environ, component(o.Log, "command")), restic: resticClient,
		clock: util.NewRealClock(), lockDir: locks, stateDir: stateDir(o.Getenv, locks),
		log: o.Log,
	})
	if err != nil {
		return nil, err
	}
	return &App{
		opts: o, plan: plan, manager: manager, restic: resticClient,
		resticRunner: resticRunner, log: o.Log,
	}, nil
}

// hostName returns the host name of the snapshots: repository.host, else the system's.
// Backup and forget both use it, so forget never selects another host's snapshots.
func hostName(r config.Repository, hostname func() (string, error)) (string, error) {
	if r.Host != "" {
		return r.Host, nil
	}
	h, err := hostname()
	switch {
	case err != nil:
		return "", fmt.Errorf("%w (set repository.host): %w", ErrNoHostname, err)
	case h == "":
		return "", fmt.Errorf("%w (set repository.host): it is empty", ErrNoHostname)
	}
	return h, nil
}

// Run checks the restic version, then runs one backup cycle. Without a usable restic the
// manager only recovers stopped services and reports the failure.
func (a *App) Run(ctx context.Context) error {
	if len(a.plan.Jobs) == 0 {
		return ErrNoJobs
	}
	logJobs(a.log, a.plan.Jobs)
	if err := a.checkRestic(ctx); err != nil {
		a.manager.Abort(ctx, err)
		return err
	}
	return a.manager.Run(ctx)
}

// Maintain checks the restic version, then runs unlock, prune and check, without
// backups (unless SkipPrune or SkipCheck leave one out): `restor maintain` on a schedule
// of its own.
func (a *App) Maintain(ctx context.Context) error {
	if err := a.checkRestic(ctx); err != nil {
		return err
	}
	return a.manager.Maintain(ctx, backup.Maintenance{
		Prune: !a.opts.SkipPrune, Check: !a.opts.SkipCheck,
	})
}

// checkRestic fails when restic is missing or older than restor supports, before any
// service is stopped, and warns when it is newer than restor was tested with.
func (a *App) checkRestic(ctx context.Context) error {
	v, err := a.restic.Version(ctx)
	if err != nil {
		return err
	}
	oldest, newest := restic.Supported()
	if !v.AtLeast(oldest) {
		return fmt.Errorf("%w: %s, restor needs %s or newer", ErrResticVersion, v, oldest)
	}
	log := a.log.Info()
	if !newest.AtLeast(v) {
		log = a.log.Warn().Stringer("newest_tested", newest)
	}
	log.Stringer("restic_version", v).Msg(resticVersionMessage(newest.AtLeast(v)))
	return nil
}

func resticVersionMessage(tested bool) string {
	if tested {
		return "restic found"
	}
	return "restic is newer than the releases restor was tested with; please report problems"
}

// Stdio are the standard streams of `restor restic`.
type Stdio = command.Stdio

// Restic runs restic with args, the repository settings and env file, connected to
// stdio: `restor restic snapshots` and the like.
func (a *App) Restic(ctx context.Context, stdio Stdio, args []string) error {
	global := globalArgs(a.plan.Repository)
	return a.resticRunner.Attach(ctx, stdio, "restic", slices.Concat(global, args)...)
}

// Snapshots lists the snapshots of the selected jobs (all jobs when none were named),
// connected to stdio: `restor snapshots web` is `restor restic snapshots --tag=web` with
// the job name checked against the configuration. With all, or without jobs, it lists
// every snapshot of the repository, also those of renamed or removed jobs.
func (a *App) Snapshots(ctx context.Context, stdio Stdio, all bool) error {
	var tags []string
	if !all {
		for _, j := range a.plan.Jobs {
			tags = append(tags, j.Name)
		}
	}
	args := slices.Concat(globalArgs(a.plan.Repository), []string{"snapshots"},
		restic.SnapshotsFlags{Tags: tags}.Args())
	return a.resticRunner.Attach(ctx, stdio, "restic", args...)
}

// RestoreOptions are the options of Restore.
type RestoreOptions struct {
	// Snapshot is the ID of the restored snapshot (the short ID works).
	Snapshot string
	// Target restores below this directory; InPlace restores to the original paths.
	// Exactly one of them is set.
	Target  string
	InPlace bool
	// Apply writes the files; without it, restic only lists what it would do.
	Apply bool
	// Include, IInclude, Exclude and IExclude select the restored files by pattern.
	Include, IInclude, Exclude, IExclude []string
	// Overwrite is always, if-changed, if-newer or never; empty keeps restic's default.
	Overwrite string
	// Verify reads the restored files back.
	Verify bool
}

// Restore runs restic restore for one snapshot, connected to stdio so that restic shows
// its progress. It is a dry run unless o.Apply is set. It only restores files: stopping
// the services that use them is left to the user.
func (a *App) Restore(ctx context.Context, stdio Stdio, o RestoreOptions) error {
	flags, err := restoreFlags(o)
	if err != nil {
		return err
	}
	if err := a.checkRestic(ctx); err != nil {
		return err
	}
	log := a.log.With().Str("snapshot", o.Snapshot).Str("target", flags.Target).
		Bool("dry_run", flags.DryRun).Logger()
	log.Info().Msg("restoring snapshot")
	args := slices.Concat(globalArgs(a.plan.Repository), []string{"restore"},
		flags.Args())
	if err := a.resticRunner.Attach(ctx, stdio, "restic", args...); err != nil {
		return err
	}
	if flags.DryRun {
		log.Info().Msg("dry run completed, nothing was written; pass --apply to restore")
		return nil
	}
	log.Info().Msg("restore completed")
	return nil
}

// restoreFlags maps o onto the restic restore flags and validates them.
func restoreFlags(o RestoreOptions) (restic.RestoreFlags, error) {
	if (o.Target == "") == !o.InPlace {
		return restic.RestoreFlags{}, ErrRestoreTarget
	}
	target := o.Target
	if o.InPlace {
		target = "/" // restic restores the snapshot's absolute paths below the target
	}
	f := restic.RestoreFlags{
		Snapshot: o.Snapshot, Target: target, DryRun: !o.Apply, Include: o.Include,
		IInclude: o.IInclude, Exclude: o.Exclude, IExclude: o.IExclude,
		Overwrite: o.Overwrite, Verify: o.Verify,
	}
	return f, f.Validate()
}

// Describe writes the validated plan to w: the job files it includes, the jobs in the
// order they start with concurrency 1, with their type, what they wait for and what they
// back up, then each distinct retention policy once, labelled in the table. The
// repository URL is left out, it may hold credentials.
func (a *App) Describe(w io.Writer) error {
	jobs := a.orderedJobs()
	labels, groups := keepGroups(jobs)
	tw := tabwriter.NewWriter(w, 0, 0, columnPadding, ' ', 0)
	_, _ = fmt.Fprintf(tw, "host:\t%s\n", or(a.plan.Repository.Host, "(system host name)"))
	_, _ = fmt.Fprintf(tw, "concurrency:\t%d (0 = all at once)\n", a.plan.Concurrency)
	_, _ = fmt.Fprintf(tw, "prune:\t%t\n", a.plan.Repository.Prune)
	_, _ = fmt.Fprintf(tw, "check:\t%s\n", checkLabel(a.plan.Repository))
	for _, file := range a.plan.Included {
		_, _ = fmt.Fprintf(tw, "included:\t%s\n", file)
	}
	if len(jobs) == 0 {
		_, _ = fmt.Fprintln(tw, "\nno jobs configured: restor run has nothing to back up")
		return tw.Flush()
	}
	_, _ = fmt.Fprintln(tw, "\nJOB\tTYPE\tAFTER\tREQUIRES\tSTOP\tSTART ALL\tKEEP\tSOURCES")
	for _, j := range jobs {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\t%t\t%s\t%s\n", j.Name,
			or(j.Type, "files"), or(strings.Join(j.After, ","), "-"),
			or(strings.Join(j.Requires, ","), "-"), j.StopsServices(), j.StartsAll(),
			labels[j.Name], sourcesLabel(j))
	}
	_, _ = fmt.Fprintln(tw, "\nKEEP")
	for _, g := range groups {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t(%s)\n", g.label, g.policy, strings.Join(g.jobs, ", "))
	}
	return tw.Flush()
}

// checkLabel says whether the run ends with restic check, and how much data it (and
// restor maintain) reads.
func checkLabel(r config.Repository) string {
	reads := "structure only"
	if r.CheckReadDataSubset != "" {
		reads = "reads " + r.CheckReadDataSubset + " of the data"
	}
	if !r.Check {
		return "false (restor maintain: " + reads + ")"
	}
	return "true (" + reads + ")"
}

// sourcesLabel is what a job backs up: its sources, or the command whose output it saves.
func sourcesLabel(j config.Job) string {
	if j.FromStdin() {
		return "stdin: " + commandLabel(j.StdinCommand)
	}
	return strings.Join(j.Sources, " ")
}

// commandLabel joins the arguments of a command, quoting those that contain spaces or
// quotes, so that each argument stays recognisable.
func commandLabel(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = a
		if strings.ContainsAny(a, " \t\n\"'") {
			quoted[i] = strconv.Quote(a)
		}
	}
	return strings.Join(quoted, " ")
}

// orderedJobs returns the jobs in the order they start with concurrency 1.
func (a *App) orderedJobs() []config.Job {
	byName := map[string]config.Job{}
	for _, j := range a.plan.Jobs {
		byName[j.Name] = j
	}
	order := a.manager.Order()
	jobs := make([]config.Job, 0, len(order))
	for _, name := range order {
		jobs = append(jobs, byName[name])
	}
	return jobs
}

// keepGroup is one retention policy and the jobs that use it.
type keepGroup struct {
	label, policy string
	jobs          []string
}

// keepGroups labels each distinct retention policy of jobs A, B, … in order of first use
// ("-" for jobs that are never forgotten) and returns the label of every job and the
// groups in label order.
func keepGroups(jobs []config.Job) (map[string]string, []keepGroup) {
	labels := map[string]string{}
	index := map[string]int{} // policy → position in groups
	var groups []keepGroup
	next := 0 // the next letter label
	for _, j := range jobs {
		policy := strings.ReplaceAll(strings.Join(keep(j.Keep).Args(), " "), "--keep-", "")
		i, seen := index[policy]
		if !seen {
			g := keepGroup{label: "-", policy: "never forgotten"}
			if policy != "" {
				g = keepGroup{label: keepLabel(next), policy: policy}
				next++
			}
			i = len(groups)
			index[policy] = i
			groups = append(groups, g)
		}
		groups[i].jobs = append(groups[i].jobs, j.Name)
		labels[j.Name] = groups[i].label
	}
	return labels, groups
}

// keepLabel returns the n-th label: A … Z, then AA, AB, …
func keepLabel(n int) string {
	const letters = 26
	if n < letters {
		return string(rune('A' + n))
	}
	return keepLabel(n/letters-1) + keepLabel(n%letters)
}

// ShutdownTimeout returns how long Run may take after its context was cancelled, so that
// every job can restart the services it stopped.
func (a *App) ShutdownTimeout() time.Duration { return a.manager.ShutdownTimeout() }

type managerDeps struct {
	runner   *command.Runner
	restic   *restic.Client
	clock    util.Clock
	lockDir  string
	stateDir string
	log      zerolog.Logger
}

// SystemConfig is the configuration file of root, a system installation.
const SystemConfig = "/etc/restor/config.yaml"

// DefaultConfig returns the configuration file of the user uid: SystemConfig for root,
// otherwise restor/config.yaml in $XDG_CONFIG_HOME or ~/.config. It is a fixed rule, not a
// search path: falling back to another file could forget snapshots in another repository
// than intended. Empty when the user has no absolute config or home directory.
func DefaultConfig(uid int, getenv func(string) string) string {
	if uid == 0 {
		return SystemConfig
	}
	// The XDG spec ignores relative paths; so does restor, for HOME too.
	dir := getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(dir) {
		home := getenv("HOME")
		if !filepath.IsAbs(home) {
			return ""
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "restor", "config.yaml")
}

// lockDir picks the lock directory of the user running restor.
func lockDir(getenv func(string) string) string {
	return lock.DefaultDir(lock.User{
		UID: os.Getuid(), GOOS: runtime.GOOS,
		RuntimeDir: getenv("XDG_RUNTIME_DIR"), TempDir: os.TempDir(),
	})
}

// stateDir picks the directory of the records of stopped services; locks is the
// fallback for a user without a home directory.
func stateDir(getenv func(string) string, locks string) string {
	return state.DefaultDir(state.User{
		UID: os.Getuid(), StateHome: getenv("XDG_STATE_HOME"), Home: getenv("HOME"),
		Fallback: locks,
	})
}

func createManager(plan *config.Plan, o Options, d managerDeps) (*backup.Manager, error) {
	locker, err := lock.New(lock.Settings{Dir: d.lockDir})
	if err != nil {
		return nil, err
	}
	records, err := state.New(state.Settings{Dir: d.stateDir})
	if err != nil {
		return nil, err
	}
	smDeps := servicemanager.Deps{Runner: d.runner, Clock: d.clock}
	jobs := make([]backup.Job, 0, len(plan.Jobs))
	for _, j := range plan.Jobs {
		services, err := CreateServiceManager(j, smDeps)
		if err != nil {
			return nil, fmt.Errorf("app: job %s: %w", j.Name, err)
		}
		jobs = append(jobs, backup.Job{Settings: jobSettings(j, o.DryRun), Services: services})
	}
	return backup.NewManager(backup.Settings{
		Concurrency: plan.Concurrency, Prune: plan.Repository.Prune && !o.SkipPrune,
		Check: plan.Repository.Check && !o.SkipCheck, DryRun: o.DryRun, Post: plan.Post,
		AllJobs: len(o.Jobs) == 0, OnFailure: plan.OnFailure,
	}, jobs, backup.Deps{
		Restic: d.restic, Locker: locker, State: records, Hooks: d.runner,
		Log: component(d.log, "backup"),
	})
}

// CreateServiceManager builds the service manager of a job's type.
func CreateServiceManager(j config.Job, d servicemanager.Deps) (backup.Services, error) {
	switch j.Type {
	case config.TypeDockerCompose:
		return servicemanager.NewCompose(composeSettings("docker", j), d)
	case config.TypePodmanCompose:
		return servicemanager.NewCompose(composeSettings("podman", j), d)
	case config.TypeSystemd:
		return servicemanager.NewSystemd(servicemanager.SystemdSettings{
			Units: j.Units, User: j.Scope == config.ScopeUser,
		}, d)
	case config.TypeFiles:
		// Keyed by job: file jobs share no services and may run at the same time.
		return servicemanager.NewNoop(servicemanager.NoopSettings{LockKey: "files:" + j.Name}),
			nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownType, j.Type)
	}
}

func composeSettings(binary string, j config.Job) servicemanager.ComposeSettings {
	return servicemanager.ComposeSettings{
		Binary: binary, Files: j.ComposeFiles, ProjectName: j.ProjectName, Profiles: j.Profiles,
	}
}

func jobSettings(j config.Job, dryRun bool) backup.JobSettings {
	return backup.JobSettings{
		Name: j.Name, After: j.After, Requires: j.Requires, Services: j.Services,
		Sources:      backupSources(j),
		StopServices: j.StopsServices(), StartAll: j.StartsAll(), StopTimeout: j.StopTimeout,
		StartTimeout: j.StartTimeout, BackupTimeout: j.BackupTimeout,
		BackupArgs: backupFlags(j, dryRun).Args(), ForgetArgs: keep(j.Keep).Args(),
		Pre: j.Pre, Post: j.Post, OnFailure: j.OnFailure,
	}
}

// backupSources are the positional arguments of the job's backup: its sources, or the
// command whose output it backs up.
func backupSources(j config.Job) []string {
	if j.FromStdin() {
		return j.StdinCommand
	}
	return j.Sources
}

func backupFlags(j config.Job, dryRun bool) restic.BackupFlags {
	if j.FromStdin() {
		// The file selection of the defaults does not apply to a command's output.
		return restic.BackupFlags{
			StdinFromCommand: true, StdinFilename: j.StdinFilename,
			SkipIfUnchanged: j.SkipIfUnchanged, Tags: j.Tags, DryRun: dryRun,
		}
	}
	return restic.BackupFlags{
		Exclude: j.Exclude, IExclude: j.IExclude, ExcludeFile: j.ExcludeFile,
		ExcludeIfPresent: j.ExcludeIfPresent, ExcludeCaches: j.ExcludeCaches,
		ExcludeLargerThan: j.ExcludeLargerThan, OneFileSystem: j.OneFileSystem,
		SkipIfUnchanged: j.SkipIfUnchanged, Tags: j.Tags, DryRun: dryRun,
	}
}

func keep(k config.Keep) restic.Keep {
	return restic.Keep{
		Last: k.Last, Hourly: k.Hourly, Daily: k.Daily, Weekly: k.Weekly, Monthly: k.Monthly,
		Yearly: k.Yearly, Within: k.Within, WithinHourly: k.WithinHourly,
		WithinDaily: k.WithinDaily, WithinWeekly: k.WithinWeekly,
		WithinMonthly: k.WithinMonthly, WithinYearly: k.WithinYearly, Tags: k.Tags,
	}
}

func resticSettings(r config.Repository, host string) restic.Settings {
	return restic.Settings{
		Host:       host,
		GlobalArgs: globalArgs(r),
		PruneArgs:  restic.PruneFlags{MaxUnused: r.MaxUnused}.Args(),
		CheckArgs:  restic.CheckFlags{ReadDataSubset: r.CheckReadDataSubset}.Args(),
	}
}

// globalArgs are the restic flags of every command.
func globalArgs(r config.Repository) []string {
	return restic.Repository{
		BackendOptions: r.BackendOptions, LimitUpload: r.LimitUpload,
		LimitDownload: r.LimitDownload, RetryLock: r.RetryLock,
	}.Args()
}

// resticEnv is the environment of restic: the process environment, the env file and the
// repository in RESTIC_REPOSITORY, so it never shows up in arguments or debug logs. An
// empty URL leaves a RESTIC_REPOSITORY from the environment alone.
func resticEnv(environ []string, r config.Repository) []string {
	env := slices.Concat(environ, r.Env)
	if r.URL != "" {
		env = append(env, "RESTIC_REPOSITORY="+r.URL)
	}
	return env
}

func component(log zerolog.Logger, name string) zerolog.Logger {
	return log.With().Str("component", name).Logger()
}

func logJobs(log zerolog.Logger, jobs []config.Job) {
	for _, j := range jobs {
		e := log.Info().Str("job", j.Name).Str("type", or(j.Type, "files"))
		if len(j.ComposeFiles) > 0 {
			e = e.Strs("compose_files", j.ComposeFiles)
		}
		if len(j.Profiles) > 0 {
			e = e.Strs("profiles", j.Profiles)
		}
		if j.FromStdin() {
			e = e.Strs("stdin_command", j.StdinCommand)
		} else {
			e = e.Strs("sources", j.Sources)
		}
		e.Strs("after", j.After).Strs("requires", j.Requires).
			Bool("stop", j.StopsServices()).Bool("start_all", j.StartsAll()).
			Msg("job configured")
	}
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

// warnConfig warns about settings that load fine but are probably not what was meant.
func warnConfig(log zerolog.Logger, plan *config.Plan, resticEnv []string) {
	if !hasRepository(resticEnv) {
		log.Warn().Msg("no restic repository: set repository.url, or RESTIC_REPOSITORY " +
			"in the env file")
	}
	warnEnvFileMode(log, plan.Repository.EnvFile)
	warnRelativeHooks(log, plan)
	warnStoppedDumps(log, plan.Jobs)
}

// warnStoppedDumps warns about stdin_command jobs that stop all of their services: the
// command runs while they are down, so a dump through `compose exec` or from a stopped
// database fails. Stopping some of them (services) is a deliberate choice and fine.
func warnStoppedDumps(log zerolog.Logger, jobs []config.Job) {
	for _, j := range jobs {
		if j.FromStdin() && j.StopsServices() && len(j.Services) == 0 {
			log.Warn().Str("field", "jobs."+j.Name+".stdin_command").
				Msg("the command runs while all services of the job are stopped; set " +
					"stop: false if it needs them, or name the ones to stop in services")
		}
	}
}

// warnRelativeHooks warns about hooks (and stdin commands) whose program is a relative
// path such as ./backup.sh: it resolves against the working directory, which is /
// (system) or the home directory (user) under systemd, not against the config directory.
func warnRelativeHooks(log zerolog.Logger, plan *config.Plan) {
	// The setting as a config path, so the run-level hooks need no job.
	hooks := [][2]string{{"post", plan.Post}, {"on_failure", plan.OnFailure}}
	for _, j := range plan.Jobs {
		path := "jobs." + j.Name + "."
		hooks = append(hooks, [2]string{path + "pre", j.Pre},
			[2]string{path + "post", j.Post}, [2]string{path + "on_failure", j.OnFailure})
		if j.FromStdin() {
			hooks = append(hooks, [2]string{path + "stdin_command", j.StdinCommand[0]})
		}
	}
	for _, h := range hooks {
		fields := strings.Fields(h[1])
		if len(fields) > 0 && strings.Contains(fields[0], "/") && !filepath.IsAbs(fields[0]) {
			log.Warn().Str("field", h[0]).Str("hook", fields[0]).
				Msg("hook path is relative to the working directory, not to the config " +
					"file; use an absolute path")
		}
	}
}

// warnEnvFileMode warns when the env file, which usually holds the restic password, can
// be read or changed by other users. It is only a warning: the file still works.
func warnEnvFileMode(log zerolog.Logger, path string) {
	if path == "" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		return // config.Load already read it; a race here is not worth a warning
	}
	if info.Mode().Perm()&envFileOthersMask != 0 {
		log.Warn().Str("env_file", path).Str("mode", info.Mode().Perm().String()).
			Msg("env_file is accessible by other users; restrict it with chmod 600")
	}
}

// hasRepository reports whether env (KEY=value, later entries win) names a repository.
func hasRepository(env []string) bool {
	vars := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	return vars["RESTIC_REPOSITORY"] != "" || vars["RESTIC_REPOSITORY_FILE"] != ""
}

// jobBinaries returns the programs a job runs besides restic and its hooks.
func jobBinaries(j config.Job) []string {
	var binaries []string
	switch j.Type {
	case config.TypeDockerCompose:
		binaries = append(binaries, "docker")
	case config.TypePodmanCompose:
		binaries = append(binaries, "podman")
	case config.TypeSystemd:
		binaries = append(binaries, "systemctl")
	}
	if j.FromStdin() {
		binaries = append(binaries, j.StdinCommand[0])
	}
	return binaries
}

// warnMissingBinaries warns about programs the run will need but PATH does not have.
func warnMissingBinaries(log zerolog.Logger, jobs []config.Job,
	lookPath func(string) (string, error),
) {
	binaries := []string{"restic"}
	for _, j := range jobs {
		binaries = append(binaries, jobBinaries(j)...)
	}
	slices.Sort(binaries)
	for _, b := range slices.Compact(binaries) {
		if _, err := lookPath(b); err != nil {
			log.Warn().Str("binary", b).Msg("binary not found in PATH; commands using it will fail")
		}
	}
}
