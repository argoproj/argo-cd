package exec

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_timeout(t *testing.T) {
	t.Run("Default", func(t *testing.T) {
		initTimeout()
		assert.Equal(t, 90*time.Second, timeout)
		assert.Equal(t, 10*time.Second, fatalTimeout)
	})
	t.Run("Default", func(t *testing.T) {
		t.Setenv("ARGOCD_EXEC_TIMEOUT", "1s")
		t.Setenv("ARGOCD_EXEC_FATAL_TIMEOUT", "2s")
		initTimeout()
		assert.Equal(t, 1*time.Second, timeout)
		assert.Equal(t, 2*time.Second, fatalTimeout)
	})
}

func TestRun(t *testing.T) {
	out, err := Run(exec.CommandContext(t.Context(), "ls"))
	require.NoError(t, err)
	assert.NotEmpty(t, out)
}

func TestHideUsernamePassword(t *testing.T) {
	ctx := t.Context()
	_, err := RunWithRedactor(exec.CommandContext(ctx, "helm registry login https://charts.bitnami.com/bitnami", "--username", "foo", "--password", "bar"), nil)
	require.Error(t, err)

	redactor := func(text string) string {
		return regexp.MustCompile("(--username|--password) [^ ]*").ReplaceAllString(text, "$1 ******")
	}
	_, err = RunWithRedactor(exec.CommandContext(ctx, "helm registry login https://charts.bitnami.com/bitnami", "--username", "foo", "--password", "bar"), redactor)
	require.Error(t, err)
}

// This tests a cmd that properly handles a SIGTERM signal
func TestRunWithExecRunOpts(t *testing.T) {
	t.Setenv("ARGOCD_EXEC_TIMEOUT", "200ms")
	initTimeout()

	opts := ExecRunOpts{
		TimeoutBehavior: TimeoutBehavior{
			Signal:     syscall.SIGTERM,
			ShouldWait: true,
		},
	}
	_, err := RunWithExecRunOpts(exec.CommandContext(t.Context(), "sh", "-c", "trap 'trap - 15 && echo captured && exit' 15 && sleep 2"), opts)
	assert.ErrorContains(t, err, "failed timeout after 200ms")
}

// This tests a mis-behaved cmd that stalls on SIGTERM and requires a SIGKILL
func TestRunWithExecRunOptsFatal(t *testing.T) {
	t.Setenv("ARGOCD_EXEC_TIMEOUT", "200ms")
	t.Setenv("ARGOCD_EXEC_FATAL_TIMEOUT", "100ms")

	initTimeout()

	opts := ExecRunOpts{
		TimeoutBehavior: TimeoutBehavior{
			Signal:     syscall.SIGTERM,
			ShouldWait: true,
		},
	}
	// The returned error string in this case should contain a "fatal" in this case
	_, err := RunWithExecRunOpts(exec.CommandContext(t.Context(), "sh", "-c", "trap 'trap - 15 && echo captured && sleep 10000' 15 && sleep 2"), opts)
	// The expected timeout is ARGOCD_EXEC_TIMEOUT + ARGOCD_EXEC_FATAL_TIMEOUT = 200ms + 100ms = 300ms
	assert.ErrorContains(t, err, "failed fatal timeout after 300ms")
}

func Test_getCommandArgsToLog(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		args     []string
		expected string
	}{
		{
			name:     "no spaces",
			args:     []string{"sh", "-c", "cat"},
			expected: "sh -c cat",
		},
		{
			name:     "spaces",
			args:     []string{"sh", "-c", `echo "hello world"`},
			expected: `sh -c 'echo "hello world"'`,
		},
		{
			name:     "empty string arg",
			args:     []string{"sh", "-c", ""},
			expected: `sh -c ""`,
		},
		{
			name:     "escaped comma",
			args:     []string{"helm", "template", ".", "--set", `groups=a\,b`},
			expected: `helm template . --set 'groups=a\,b'`,
		},
		{
			name:     "helm list",
			args:     []string{"helm", "template", ".", "--set", "groups={a,b}"},
			expected: `helm template . --set 'groups={a,b}'`,
		},
		{
			name:     "single quote",
			args:     []string{"echo", "it's"},
			expected: `echo 'it'\''s'`,
		},
		{
			name:     "no special characters",
			args:     []string{"git", "fetch", "https://example.com/a_b-c.git", "user@host:80", "100%", "a+b,c=d"},
			expected: "git fetch https://example.com/a_b-c.git user@host:80 100% a+b,c=d",
		},
	}

	for _, tc := range testCases {
		tcc := tc
		t.Run(tcc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tcc.expected, GetCommandArgsToLog(exec.CommandContext(t.Context(), tcc.args[0], tcc.args[1:]...)))
		})
	}
}

func Test_getCommandArgsToLog_canBePastedIntoShell(t *testing.T) {
	t.Parallel()

	args := []string{
		"", " ", "plain", `a\,b`, "{a,b}", "it's", `"double"`, "$HOME", "`id`", "$(id)", "a;b", "a&b", "a|b",
		"<in", ">out", "*", "?", "[a]", "~", "#a", "!a", "line1\nline2", "tab\there", "h\u00e9llo",
	}
	pasted := GetCommandArgsToLog(exec.CommandContext(t.Context(), "printf", append([]string{`%s\0`}, args...)...))

	out, err := exec.CommandContext(t.Context(), "sh", "-c", pasted).Output()
	require.NoError(t, err)
	assert.Equal(t, args, strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"))
}

func TestRunCommand(t *testing.T) {
	hook := test.NewGlobal()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(log.InfoLevel)

	message, err := RunCommand("echo", CmdOpts{Redactor: Redact([]string{"world"})}, "hello world")
	require.NoError(t, err)
	assert.Equal(t, "hello world", message)

	assert.Len(t, hook.Entries, 2)

	entry := hook.Entries[0]
	assert.Equal(t, log.InfoLevel, entry.Level)
	assert.Equal(t, "echo 'hello ******'", entry.Message)
	assert.Contains(t, entry.Data, "dir")
	assert.Contains(t, entry.Data, "execID")

	entry = hook.Entries[1]
	assert.Equal(t, log.DebugLevel, entry.Level)
	assert.Equal(t, "hello ******\n", entry.Message)
	assert.Contains(t, entry.Data, "duration")
	assert.Contains(t, entry.Data, "execID")
}

func TestRunCommandSignal(t *testing.T) {
	hook := test.NewGlobal()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(log.InfoLevel)

	timeoutBehavior := TimeoutBehavior{Signal: syscall.SIGTERM, ShouldWait: true}
	output, err := RunCommand("sh", CmdOpts{Timeout: 200 * time.Millisecond, TimeoutBehavior: timeoutBehavior}, "-c", "trap 'trap - 15 && echo captured && exit' 15 && sleep 2")
	assert.Equal(t, "captured", output)
	require.EqualError(t, err, "`sh -c 'trap '\\''trap - 15 && echo captured && exit'\\'' 15 && sleep 2'` failed timeout after 200ms")

	assert.Len(t, hook.Entries, 3)
}

func TestTrimmedOutput(t *testing.T) {
	message, err := RunCommand("printf", CmdOpts{}, "hello world")
	require.NoError(t, err)
	assert.Equal(t, "hello world", message)
}

func TestRunCommandExitErr(t *testing.T) {
	hook := test.NewGlobal()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(log.InfoLevel)

	output, err := RunCommand("sh", CmdOpts{Redactor: Redact([]string{"world"})}, "-c", "echo hello world && echo my-error >&2 && exit 1")
	assert.Equal(t, "hello world", output)
	require.EqualError(t, err, "`sh -c 'echo hello ****** && echo my-error >&2 && exit 1'` failed exit status 1: my-error")

	assert.Len(t, hook.Entries, 3)

	entry := hook.Entries[0]
	assert.Equal(t, log.InfoLevel, entry.Level)
	assert.Equal(t, "sh -c 'echo hello ****** && echo my-error >&2 && exit 1'", entry.Message)
	assert.Contains(t, entry.Data, "dir")
	assert.Contains(t, entry.Data, "execID")

	entry = hook.Entries[1]
	assert.Equal(t, log.DebugLevel, entry.Level)
	assert.Equal(t, "hello ******\n", entry.Message)
	assert.Contains(t, entry.Data, "duration")
	assert.Contains(t, entry.Data, "execID")

	entry = hook.Entries[2]
	assert.Equal(t, log.ErrorLevel, entry.Level)
	assert.Equal(t, "`sh -c 'echo hello ****** && echo my-error >&2 && exit 1'` failed exit status 1: my-error", entry.Message)
	assert.Contains(t, entry.Data, "execID")
}

func TestRunCommandErr(t *testing.T) {
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(log.InfoLevel)

	output, err := RunCommand("sh", CmdOpts{Redactor: Redact([]string{"world"})}, "-c", ">&2 echo 'failure'; false")
	assert.Empty(t, output)
	assert.EqualError(t, err, "`sh -c '>&2 echo '\\''failure'\\''; false'` failed exit status 1: failure")
}

func TestRunCommandErrQuotesArgs(t *testing.T) {
	_, err := RunCommand("sh", CmdOpts{}, "-c", "exit 1", "sh", `groups=a\,b`)
	assert.EqualError(t, err, "`sh -c 'exit 1' sh 'groups=a\\,b'` failed exit status 1")
}

func TestRunCommandErrRedactsQuotedArgs(t *testing.T) {
	testCases := []struct {
		name     string
		redactor func(text string) string
		args     []string
		expected string
	}{
		{
			name:     "secret changed by quoting",
			redactor: Redact([]string{"pa'ss"}),
			args:     []string{"https://user:pa'ss@example.com"},
			expected: "`sh -c 'exit 1' sh 'https://user:******@example.com'` failed exit status 1",
		},
		{
			name: "redactor that needs the flag and its value",
			redactor: func(text string) string {
				return regexp.MustCompile("--password [^ ]*").ReplaceAllString(text, "--password ******")
			},
			args:     []string{"--password", "pa$$"},
			expected: "`sh -c 'exit 1' sh --password ******` failed exit status 1",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			hook := test.NewGlobal()

			_, err := RunCommand("sh", CmdOpts{Redactor: tc.redactor}, append([]string{"-c", "exit 1", "sh"}, tc.args...)...)
			require.EqualError(t, err, tc.expected)

			for _, entry := range hook.AllEntries() {
				assert.NotContains(t, entry.Message, tc.args[len(tc.args)-1])
				assert.NotContains(t, entry.Message, "pa'")
			}
		})
	}
}

func TestRunInDir(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "pwd")
	cmd.Dir = "/"
	message, err := RunCommandExt(cmd, CmdOpts{})
	require.NoError(t, err)
	assert.Equal(t, "/", message)
}

func TestRedact(t *testing.T) {
	assert.Empty(t, Redact(nil)(""))
	assert.Empty(t, Redact([]string{})(""))
	assert.Empty(t, Redact([]string{"foo"})(""))
	assert.Equal(t, "foo", Redact([]string{})("foo"))
	assert.Equal(t, "******", Redact([]string{"foo"})("foo"))
	assert.Equal(t, "****** ******", Redact([]string{"foo", "bar"})("foo bar"))
	assert.Equal(t, "****** ******", Redact([]string{"foo"})("foo foo"))
}

func TestRunCommandTimeout(t *testing.T) {
	hook := test.NewGlobal()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(log.InfoLevel)

	output, err := RunCommand("sh", CmdOpts{Timeout: 500 * time.Millisecond}, "-c", "echo hello world && echo my-error >&2 && sleep 2")
	assert.Equal(t, "hello world", output)
	require.EqualError(t, err, "`sh -c 'echo hello world && echo my-error >&2 && sleep 2'` failed timeout after 500ms")

	assert.Len(t, hook.Entries, 3)

	entry := hook.Entries[0]
	assert.Equal(t, log.InfoLevel, entry.Level)
	assert.Equal(t, "sh -c 'echo hello world && echo my-error >&2 && sleep 2'", entry.Message)
	assert.Contains(t, entry.Data, "dir")
	assert.Contains(t, entry.Data, "execID")

	entry = hook.Entries[1]
	assert.Equal(t, log.DebugLevel, entry.Level)
	assert.Equal(t, "hello world\n", entry.Message)
	assert.Contains(t, entry.Data, "duration")
	assert.Contains(t, entry.Data, "execID")

	entry = hook.Entries[2]
	assert.Equal(t, log.ErrorLevel, entry.Level)
	assert.Equal(t, "`sh -c 'echo hello world && echo my-error >&2 && sleep 2'` failed timeout after 500ms", entry.Message)
	assert.Contains(t, entry.Data, "execID")
}

func TestRunCaptureStderr(t *testing.T) {
	output, err := RunCommand("sh", CmdOpts{CaptureStderr: true}, "-c", "echo hello world && echo my-error >&2 && exit 0")
	assert.Equal(t, "hello world\nmy-error", output)
	assert.NoError(t, err)
}

func TestRunWithExecRunOptsCaptureStderr(t *testing.T) {
	ctx := t.Context()
	cmd := exec.CommandContext(ctx, "sh", "-c", "echo hello world && echo my-error >&2 && exit 0")
	output, err := RunWithExecRunOpts(cmd, ExecRunOpts{CaptureStderr: true})
	assert.Equal(t, "hello world\nmy-error", output)
	assert.NoError(t, err)
}

func TestRunCommandExt_timeoutDoesNotRaceOnOutputBuffers(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "echo hi; sleep 1; echo bye")
	_, err := RunCommandExt(cmd, CmdOpts{Timeout: 200 * time.Millisecond})
	require.Error(t, err)
	// Keep the process alive past RunCommandExt's return so the race detector
	// can observe a write to the output buffers after they were read.
	time.Sleep(1500 * time.Millisecond)
}

func TestRunCommandExt_timeoutWithoutWaitDoesNotLeakGoroutine(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 5 {
		cmd := exec.CommandContext(t.Context(), "sleep", "5")
		_, err := RunCommandExt(cmd, CmdOpts{Timeout: 100 * time.Millisecond})
		require.Error(t, err)
	}
	// Eventually calls the condition from its own goroutine, so the count is one higher while it runs.
	require.Eventually(t, func() bool {
		return runtime.NumGoroutine() <= before+1
	}, 2*time.Second, 20*time.Millisecond)
}

func TestRunCommandExt_timeoutDoesNotWaitForGrandchildPipe(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "sleep 30 & wait")
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := RunCommandExt(cmd, CmdOpts{
			Timeout:      200 * time.Millisecond,
			FatalTimeout: 500 * time.Millisecond,
			TimeoutBehavior: TimeoutBehavior{
				Signal:     syscall.SIGTERM,
				ShouldWait: true,
			},
		})
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		require.Less(t, time.Since(start), 3*time.Second)
	case <-time.After(3 * time.Second):
		t.Fatal("command did not return after the timeout")
	}
}

func TestRunCommandExt_contextCancelDoesNotRaceOnWaitDelay(t *testing.T) {
	// os/exec starts a goroutine in Start that reads WaitDelay once the context
	// is done, so WaitDelay must not be written after Start.
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sleep", "5")
	_, err := RunCommandExt(cmd, CmdOpts{Timeout: 5 * time.Second, FatalTimeout: time.Second})
	require.Error(t, err)
}

func TestRunWithExecRunOptsStderrWriter(t *testing.T) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "printf stdout && printf stderr >&2")
	output, err := RunWithExecRunOpts(cmd, ExecRunOpts{StderrWriter: &stderr})
	require.NoError(t, err)
	assert.Equal(t, "stdout", output)
	assert.Equal(t, "stderr", stderr.String())
}
