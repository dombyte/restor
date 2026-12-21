package servicemanager

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dombyte/restor/internal/servicemanager/mocks"
)

const composeFile = "/srv/app/compose.yml"

func newCompose(t *testing.T) (*Compose, *mocks.MockRunner) {
	t.Helper()
	d, r, _ := newDeps(t)
	c, err := NewCompose(ComposeSettings{Binary: "podman", Files: []string{composeFile}}, d)
	require.NoError(t, err)
	return c, r
}

// expectCompose expects `podman compose -f <file> <args>`.
func expectCompose(r *mocks.MockRunner, args ...any) *mock.Call {
	all := append([]any{mock.Anything, "podman", "compose", "-f", composeFile}, args...)
	return r.On("Run", all...)
}

func TestCompose_LockKeys(t *testing.T) {
	t.Parallel()
	c, _ := newCompose(t)
	assert.Equal(t, []string{"compose:" + composeFile}, c.LockKeys())
}

func TestCompose_OverrideFiles(t *testing.T) {
	t.Parallel()
	d, r, _ := newDeps(t)
	files := []string{composeFile, "/srv/app/compose.override.yml"}
	c, err := NewCompose(ComposeSettings{
		Binary: "docker", Files: files, ProjectName: "shop", Profiles: []string{"a", "b"},
	}, d)
	require.NoError(t, err)
	r.On("Run", mock.Anything, "docker", "compose", "-f", files[0], "-f", files[1],
		"-p", "shop", "--profile", "a", "--profile", "b", "config", "--services").
		Return([]byte("web\nextra\n"), nil).Once()

	got, err := c.All(context.Background(), nil)

	require.NoError(t, err)
	assert.Equal(t, []string{"web", "extra"}, got, "services of the override too")
	assert.Equal(t, []string{"compose:" + composeFile}, c.LockKeys(), "the project's file only")
}

func TestCompose_Running(t *testing.T) {
	t.Parallel()
	ps := []byte(`{"Service":"web","State":"running"}` + "\n" +
		`{"Service":"db","State":"exited"}`)
	c, r := newCompose(t)
	expectCompose(r, "ps", "--format", "json").Return(ps, nil).Once()
	requested := []string{"web", "db"}
	got, err := c.Running(context.Background(), requested)
	require.NoError(t, err, "no config --services: ps reported both services")
	assert.Equal(t, []string{"web"}, got)
	assert.Equal(t, []string{"web", "db"}, requested, "requested is not modified")

	expectCompose(r, "ps", "--format", "json").Return(ps, nil).Once()
	expectCompose(r, "config", "--services").Return([]byte("web\ndb\njob\n\n"), nil).Once()
	got, err = c.Running(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"web"}, got)

	expectCompose(r, "ps", "--format", "json").Return(nil, assert.AnError).Once()
	_, err = c.Running(context.Background(), []string{"web"})
	require.ErrorIs(t, err, assert.AnError)

	expectCompose(r, "ps", "--format", "json").Return(ps, nil).Once()
	_, err = c.Running(context.Background(), []string{"web", "postgress"})
	require.ErrorIs(t, err, errUnknownService, "a typo must not skip the stop silently")
	assert.Contains(t, err.Error(), `"postgress"`)
}

func TestCompose_All(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "config", "--services").Return([]byte("web\ndb\n"), nil).Once()

	got, err := c.All(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"web", "db"}, got, "every service, running or not")
	got[0] = "changed"
	got, err = c.All(context.Background(), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"web", "db"}, got, "listed once, callers get copies")
	got, err = c.All(context.Background(), []string{"db"})
	require.NoError(t, err)
	assert.Equal(t, []string{"db"}, got)
	_, err = c.All(context.Background(), []string{"cache"})
	require.ErrorIs(t, err, errUnknownService)
}

func TestCompose_RunningListFails(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "ps", "--format", "json").Return(nil, nil).Once()
	expectCompose(r, "config", "--services").Return(nil, assert.AnError).Once()

	_, err := c.Running(context.Background(), []string{"web"})

	require.ErrorIs(t, err, assert.AnError)
}

func TestCompose_Stop(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "stop", "-t", "10", "web", "db").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"web","State":"running"}`), nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"other","State":"running"}`), nil).Once()

	ok, err := c.Stop(context.Background(), []string{"web", "db"}, 10*time.Second)

	require.NoError(t, err)
	assert.True(t, ok)
}

func TestCompose_StopRoundsUpToSeconds(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "stop", "-t", "1", "web").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").Return(nil, nil).Once()

	ok, err := c.Stop(context.Background(), []string{"web"}, 500*time.Millisecond)

	require.NoError(t, err)
	assert.True(t, ok, "-t 0 would kill the containers without a grace period")
}

func TestCompose_StopTimeout(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "stop", "-t", "1", "web").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`[{"Service":"web","State":"running"}]`), nil)

	ok, err := c.Stop(context.Background(), []string{"web"}, time.Second)

	require.NoError(t, err)
	assert.False(t, ok)
}

func TestCompose_StopNoContainers(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "stop", "-t", "1", "web").
		Return(nil, fmt.Errorf("%w: No containers to stop", assert.AnError)).Once()
	expectCompose(r, "ps", "--format", "json").Return(nil, nil).Once()

	ok, err := c.Stop(context.Background(), []string{"web"}, time.Second)

	require.NoError(t, err)
	assert.True(t, ok)
}

func TestCompose_StopFails(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "stop", "-t", "1", "web").Return([]byte("boom"), assert.AnError).Once()

	_, err := c.Stop(context.Background(), []string{"web"}, time.Second)

	require.ErrorIs(t, err, assert.AnError)
}

func TestCompose_StopStatusFails(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "stop", "-t", "1", "web").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").Return([]byte("not json"), nil)

	_, err := c.Stop(context.Background(), []string{"web"}, time.Second)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "status of "+composeFile)
}

func TestCompose_StartAndStopNothing(t *testing.T) {
	t.Parallel()
	c, _ := newCompose(t)
	ok, err := c.Stop(context.Background(), nil, time.Second)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = c.Start(context.Background(), nil, time.Second)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestCompose_StartFails(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "start", "web").Return(nil, assert.AnError).Once()

	_, err := c.Start(context.Background(), []string{"web"}, time.Second)

	require.ErrorIs(t, err, assert.AnError)
}

func TestParseComposePs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		out     string
		want    map[string]string // service → state
		wantErr bool
	}{
		{name: "empty", out: " \n", want: map[string]string{}},
		{
			name: "docker json lines",
			out: `{"Service":"web","State":"running","Labels":"a=b,c=d"}` + "\n\n" +
				`{"Service":"db","State":"exited"}`,
			want: map[string]string{"web": "running", "db": "exited"},
		},
		{
			name: "podman array with labels",
			out:  `[{"State":"running","Labels":{"com.docker.compose.service":"web"}}]`,
			want: map[string]string{"web": "running"},
		},
		{name: "broken array", out: `[{"State":`, wantErr: true},
		{name: "broken line", out: `{"State":"running"}` + "\nnope", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			entries, err := parseComposePs([]byte(tt.out))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got := map[string]string{}
			for _, e := range entries {
				got[e.service()] = e.State
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCompose_Start(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "start", "web", "db").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"web","State":"running"}`), nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"web","State":"running"}`+"\n"+
			`{"Service":"db","State":"running"}`), nil).Twice()

	ok, err := c.Start(context.Background(), []string{"web", "db"}, time.Minute)

	require.NoError(t, err)
	assert.True(t, ok, "returns once all services run at two polls in a row")
}

func TestCompose_StartTimeout(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "start", "web").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"web","State":"restarting"}`), nil)

	ok, err := c.Start(context.Background(), []string{"web"}, time.Second)

	require.NoError(t, err)
	assert.False(t, ok)
}

func TestCompose_StartExited(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "start", "web", "db").Return(nil, nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`[{"Service":"web","State":"running"},`+
			`{"Service":"db","State":"exited"}]`), nil).Once()

	ok, err := c.Start(context.Background(), []string{"web", "db"}, time.Hour)

	require.ErrorIs(t, err, errStartFailed, "no wait for the timeout")
	assert.Contains(t, err.Error(), ": db")
	assert.False(t, ok)
}

func TestCompose_StartCrashesAtOnce(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "start", "web").Return(nil, nil).Once()
	// Right after the start, a container that crashes at once is still "Up".
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"web","State":"running"}`), nil).Once()
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`{"Service":"web","State":"exited"}`), nil).Once()

	_, err := c.Start(context.Background(), []string{"web"}, time.Hour)

	require.ErrorIs(t, err, errStartFailed)
}

func TestCompose_DockerListsAllContainers(t *testing.T) {
	t.Parallel()
	d, r, _ := newDeps(t)
	c, err := NewCompose(ComposeSettings{Binary: "docker", Files: []string{composeFile}}, d)
	require.NoError(t, err)
	r.On("Run", mock.Anything, "docker", "compose", "-f", composeFile, "start", "web").
		Return(nil, nil).Once()
	// Without --all, Docker would not list the exited container at all.
	r.On("Run", mock.Anything, "docker", "compose", "-f", composeFile, "ps", "--format",
		"json", "--all").Return([]byte(`{"Service":"web","State":"dead"}`), nil).Once()

	_, err = c.Start(context.Background(), []string{"web"}, time.Hour)

	require.ErrorIs(t, err, errStartFailed)
}

func TestCompose_RunningWinsOverExited(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "start", "web").Return(nil, nil).Once()
	// Two replicas, one of them exited: the service runs.
	expectCompose(r, "ps", "--format", "json").
		Return([]byte(`[{"Service":"web","State":"running"},`+
			`{"Service":"web","State":"exited"}]`), nil).Twice()

	ok, err := c.Start(context.Background(), []string{"web"}, time.Hour)

	require.NoError(t, err)
	assert.True(t, ok)
}

// A crash-looping container can start and write during the backup: it is up.
func TestCompose_RunningIncludesRestarting(t *testing.T) {
	t.Parallel()
	c, r := newCompose(t)
	expectCompose(r, "ps", "--format", "json").Return([]byte(
		`[{"Service":"web","State":"restarting"},{"Service":"web","State":"exited"},`+
			`{"Service":"db","State":"running"}]`), nil).Once()

	got, err := c.Running(context.Background(), []string{"web", "db"})

	require.NoError(t, err)
	assert.Equal(t, []string{"web", "db"}, got)
}
