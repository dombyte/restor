package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hookEnv is a sandbox for the example hooks: fake curl, sendmail and hostname that log
// what they are given, and a hooks.conf with every setting.
type hookEnv struct {
	dir, log string
}

func newHookEnv(t *testing.T) hookEnv {
	t.Helper()
	dir := t.TempDir()
	h := hookEnv{dir: dir, log: filepath.Join(dir, "sent")}
	files := map[string]string{
		"curl": `#!/bin/sh
echo "curl $*" >>"$SENT"
prev=
for a; do
	if [ "$prev" = -K ]; then cat "$a" >>"$SENT"; fi
	prev=$a
done
cat >>"$SENT"
echo >>"$SENT"
`,
		"sendmail": "#!/bin/sh\ncat >>\"$SENT\"\n",
		"hostname": "#!/bin/sh\necho box\n",
		"hooks.conf": "HC_PING_KEY=ping-key\nMAIL_TO=me@example.com\n" +
			"NTFY_URL=https://ntfy.example/t\nNTFY_TOKEN=ntfy-token\n" +
			"NOTIFYAPP_ID=dev\nNOTIFYAPP_TOKEN=app-token\nPROM_TEXTFILE_DIR='" + dir + "'\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o700))
	}
	return h
}

// run runs an example hook as the top-level post hook of a run with the given variables.
func (h hookEnv) run(t *testing.T, script string, vars ...string) {
	t.Helper()
	path := filepath.Join("..", "example", "hooks", script)
	// Only sh reads the script; opening it here reruns the cached test when it changes.
	_, err := os.ReadFile(path)
	require.NoError(t, err)
	cmd := exec.Command("/bin/sh", path)
	cmd.Env = append([]string{
		"PATH=" + h.dir + ":/usr/bin:/bin", "SENT=" + h.log,
		"RESTOR_HOOKS_CONF=" + filepath.Join(h.dir, "hooks.conf"),
		"RESTOR_HOOK=post", "RESTOR_COMMAND=run",
	}, vars...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Empty(t, string(out))
}

func (h hookEnv) read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, name))
	require.NoError(t, err)
	return string(data)
}

// failedRun are the variables of a run in which web failed and db was backed up.
func failedRun() []string {
	return []string{
		"RESTOR_STATUS=failed", "RESTOR_JOBS=db,web", "RESTOR_SUCCEEDED_JOBS=db",
		"RESTOR_INCOMPLETE_JOBS=", "RESTOR_FAILED_JOBS=web",
		"RESTOR_SNAPSHOT_IDS=db=0123456789abcdef", "RESTOR_ERROR=first; second",
	}
}

func TestExampleHooks_ReportFailedRun(t *testing.T) {
	t.Parallel()
	tests := []struct {
		script string
		want   []string
	}{
		{"healthchecks.sh", []string{"ping-key/restor/fail", "failed: web", "first; second"}},
		{"mail.sh", []string{
			"To: me@example.com", "Subject: [restor box] 1 of 2 jobs failed",
			"db: backed up, snapshot 01234567", "web: FAILED", "Errors:\nfirst\nsecond",
		}},
		{"ntfy.sh", []string{
			"https://ntfy.example/t", "Title: restor on box: 1 of 2 jobs failed",
			"Priority: high", "✅ db: snapshot 01234567", "❌ web: failed", "first\nsecond",
		}},
		{"notifyapp.sh", []string{
			"notify-json/dev", "1 of 2 jobs failed", `❌ web: failed\n\nfirst\nsecond`,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.script, func(t *testing.T) {
			t.Parallel()
			h := newHookEnv(t)

			h.run(t, tt.script, failedRun()...)

			sent := h.read(t, "sent")
			for _, want := range tt.want {
				assert.Contains(t, sent, want)
			}
			// Other users can read a process's arguments.
			for line := range strings.SplitSeq(sent, "\n") {
				if strings.HasPrefix(line, "curl ") {
					for _, secret := range []string{"ping-key", "ntfy-token", "app-token"} {
						assert.NotContains(t, line, secret)
					}
				}
			}
		})
	}
}

// The second run does not include db: its metrics stay, web's are replaced.
func TestExampleHooks_PrometheusKeepsOtherJobs(t *testing.T) {
	t.Parallel()
	h := newHookEnv(t)
	h.run(t, "prometheus.sh", failedRun()...)
	first := h.read(t, "restor.prom")
	assert.Contains(t, first, `restor_run_status{status="failed"} 1`)
	assert.Contains(t, first, `restor_job_status{job="web",status="failed"} 1`)
	assert.Contains(t, first, `restor_job_last_success_timestamp_seconds{job="db"}`)

	h.run(t, "prometheus.sh", "RESTOR_STATUS=success", "RESTOR_JOBS=web",
		"RESTOR_SUCCEEDED_JOBS=web")

	second := h.read(t, "restor.prom")
	assert.Contains(t, second, `restor_job_status{job="web",status="success"} 1`)
	assert.Contains(t, second, `restor_job_status{job="db",status="success"} 1`)
	assert.Contains(t, second, `restor_job_last_success_timestamp_seconds{job="db"}`)
	assert.Contains(t, second, `restor_job_last_success_timestamp_seconds{job="web"}`)
}
