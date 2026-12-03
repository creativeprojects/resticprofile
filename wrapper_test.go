package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/creativeprojects/clog"
	"github.com/creativeprojects/resticprofile/config"
	"github.com/creativeprojects/resticprofile/constants"
	"github.com/creativeprojects/resticprofile/monitor"
	"github.com/creativeprojects/resticprofile/monitor/mocks"
	"github.com/creativeprojects/resticprofile/monitor/status"
	"github.com/creativeprojects/resticprofile/platform"
	"github.com/creativeprojects/resticprofile/restic"
	"github.com/creativeprojects/resticprofile/shell"
	"github.com/creativeprojects/resticprofile/term"
	"github.com/creativeprojects/resticprofile/util/collect"
	"github.com/creativeprojects/resticprofile/util/maybe"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidResticArgumentsList(t *testing.T) {
	t.Parallel()

	wrapper := &resticWrapper{}

	for _, command := range restic.CommandNames() {
		t.Run(command, func(t *testing.T) {
			resticVersion := wrapper.getResticVersion()
			cmd, _ := restic.GetCommandForVersion(command, resticVersion, true)
			require.NotNil(t, cmd)
			defaultOptions := restic.GetDefaultOptionsForVersion(resticVersion, true)
			require.NotEmpty(t, defaultOptions)

			arguments := wrapper.validResticArgumentsList(command)

			// an option may be declared once per OS (e.g. with a different FromVersion)
			available := make(map[string]bool)
			for _, options := range [][]restic.Option{cmd.GetOptions(), defaultOptions} {
				for _, option := range options {
					if option.Name != "" {
						available["--"+option.Name] = available["--"+option.Name] || option.AvailableForOS()
					}
					if option.Alias != "" {
						available["-"+option.Alias] = available["-"+option.Alias] || option.AvailableForOS()
					}
				}
			}
			for arg, isAvailable := range available {
				if isAvailable {
					assert.Contains(t, arguments, arg)
				} else {
					assert.NotContains(t, arguments, arg)
				}
			}
		})
	}
}

func TestVersionedResticArgumentsList(t *testing.T) {
	t.Parallel()

	wrapper := &resticWrapper{global: new(config.Global)}

	wrapper.global.ResticVersion = "0.14"
	arguments := wrapper.validResticArgumentsList("init")
	assert.Contains(t, arguments, "--from-repo")
	assert.Contains(t, arguments, "--repo2") // filter keeps legacy (removed) flags

	wrapper.global.ResticVersion = "0.13"
	arguments = wrapper.validResticArgumentsList("init")
	assert.Contains(t, arguments, "--repo2")
	assert.NotContains(t, arguments, "--from-repo") // exists not yet in restic 0.13
}

func TestValidArgumentsFilter(t *testing.T) {
	t.Parallel()

	wrapper := &resticWrapper{}
	validArgs := collect.All(wrapper.validResticArgumentsList(constants.CommandBackup), func(arg string) bool {
		return arg != "-x" && arg != "--xxx"
	})
	require.NotEmpty(t, validArgs)
	filter := wrapper.validArgumentsFilter(validArgs)

	for _, arg := range validArgs {
		var args []string
		list := []string{
			"-x",
			"-x=1",
			"-x 2 extra x=y",
			"--xxx",
			"--xxx=v",
			"--xxx k=v",
			arg,
			arg + "=1",
			arg + " ka=va",
			arg + " ka=va extra2",
		}

		for range 20 {
			rand.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
			args = args[:0]
			for _, item := range list {
				args = append(args, strings.Split(item, " ")...)
			}

			// Test filter when extra values are allowed (args with values must use --arg=value)
			filtered := filter(args, true)

			assert.Len(t, filtered, 11)
			for _, item := range []string{arg, arg + "=1", "ka=va", "k=v", "x=y", "extra", "extra2", "2"} {
				assert.Contains(t, filtered, item)
			}
			for _, item := range []string{"-x", "--xxx", "--xxx=v"} {
				assert.NotContains(t, filtered, item)
			}

			// Test filter when extra values are disallowed (args with values can be --arg=value or --arg value)
			filtered = filter(args, false)

			assert.Len(t, filtered, 6)
			assert.Subset(t, []string{arg, arg + "=1", "ka=va"}, filtered)
			for _, item := range []string{"-x", "--xxx", "--xxx=v", "x=y", "k=v", "extra", "extra2", "2"} {
				assert.NotContains(t, filtered, item)
			}
		}
	}
}

func TestGetEmptyEnvironment(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   "restic",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	env := wrapper.getEnvironment(false)
	assert.Empty(t, env)
}

func TestGetSingleEnvironment(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Environment = map[string]config.ConfidentialValue{
		"User": config.NewConfidentialValue("me"),
	}
	profile.ResolveConfiguration()
	ctx := &Context{
		binary:   "restic",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	env := wrapper.getEnvironment(false)
	assert.Equal(t, []string{"USER=me"}, env)
}

func TestGetMultipleEnvironment(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Environment = map[string]config.ConfidentialValue{
		"User":     config.NewConfidentialValue("me"),
		"Password": config.NewConfidentialValue("secret"),
	}
	profile.ResolveConfiguration()
	ctx := &Context{
		binary:   "restic",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)

	t.Run("getEnvironment", func(t *testing.T) {
		env := wrapper.getEnvironment(false)
		assert.Len(t, env, 2)
		assert.Contains(t, env, "USER=me")
		assert.Contains(t, env, "PASSWORD=secret")
	})

	t.Run("stringifyEnvironment", func(t *testing.T) {
		env := profile.GetEnvironment(false)
		str := wrapper.stringifyEnvironment(env)
		assert.Equal(t, "PASSWORD=×××\nUSER=me\n", str)
		assert.Equal(t, "secret", env.Get("PASSWORD"))
	})
}

func TestPreProfileScriptFail(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.RunBefore = []string{"exit 1"} // this should both work on unix shell and windows batch
	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.EqualError(t, err, "run-before on profile 'name': exit status 1")
}

func TestPostProfileScriptFail(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.RunAfter = []string{"exit 1"} // this should both work on unix shell and windows batch
	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.EqualError(t, err, "run-after on profile 'name': exit status 1")
}

func TestRunEchoProfile(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.NoError(t, err)
}

func TestPostProfileAfterFail(t *testing.T) {
	t.Parallel()

	testFile := filepath.Join(t.TempDir(), "TestPostProfileAfterFail.txt")
	_ = os.Remove(testFile)
	profile := config.NewProfile(nil, "name")
	profile.RunAfter = []string{"echo failed > " + testFile}
	ctx := &Context{
		binary:   "exit",
		profile:  profile,
		command:  "1",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.EqualError(t, err, "1 on profile 'name': exit status 1")
	assert.NoFileExistsf(t, testFile, "the run-after script should not have been running")
	_ = os.Remove(testFile)
}

func TestPostFailProfile(t *testing.T) {
	t.Parallel()

	testFile := filepath.Join(t.TempDir(), "TestPostFailProfile.txt")
	_ = os.Remove(testFile)
	profile := config.NewProfile(nil, "name")
	profile.RunAfterFail = []string{"echo failed > " + testFile}
	ctx := &Context{
		binary:   "exit",
		profile:  profile,
		command:  "1",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.EqualError(t, err, "1 on profile 'name': exit status 1")
	assert.FileExistsf(t, testFile, "the run-after-fail script has not been running")
	_ = os.Remove(testFile)
}

func TestFinallyProfile(t *testing.T) {
	t.Parallel()

	testFile := filepath.Join(t.TempDir(), "TestFinallyProfile.txt")
	defer os.Remove(testFile)

	var profile *config.Profile
	newProfile := func() {
		_ = os.Remove(testFile)
		profile = config.NewProfile(nil, "name")
		profile.RunFinally = []string{"echo finally > " + testFile}
		profile.Backup = &config.BackupSection{}
		profile.Backup.RunFinally = []string{"echo finally-backup > " + testFile}
	}

	assertFileEquals := func(t *testing.T, expected string) {
		t.Helper()
		content, err := os.ReadFile(testFile)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSpace(string(content)), expected)
	}

	t.Run("backup-before-profile", func(t *testing.T) {
		newProfile()
		ctx := &Context{
			binary:   "echo",
			profile:  profile,
			command:  "backup",
			terminal: term.NewTerminal(),
		}
		wrapper := newResticWrapper(ctx)
		err := wrapper.runProfile()
		assert.NoError(t, err)
		assertFileEquals(t, "finally")
	})

	t.Run("on-backup-only", func(t *testing.T) {
		newProfile()
		profile.RunFinally = nil
		ctx := &Context{
			binary:   "echo",
			profile:  profile,
			command:  "backup",
			terminal: term.NewTerminal(),
		}
		wrapper := newResticWrapper(ctx)
		err := wrapper.runProfile()
		assert.NoError(t, err)
		assertFileEquals(t, "finally-backup")
	})

	t.Run("on-error", func(t *testing.T) {
		newProfile()
		ctx := &Context{
			binary:   "exit",
			profile:  profile,
			command:  "1",
			terminal: term.NewTerminal(),
		}
		wrapper := newResticWrapper(ctx)
		err := wrapper.runProfile()
		assert.EqualError(t, err, "1 on profile 'name': exit status 1")
		assertFileEquals(t, "finally")
	})
}

func Example_runProfile() {
	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	if err != nil {
		log.Fatal(err)
	}
	// Output: test
}

func TestRunRedirectOutputOfEchoProfile(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.NoError(t, err)
	assert.Equal(t, "test", strings.TrimSpace(buffer.String()))
}

func TestDryRun(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	wrapper := newResticWrapper(&Context{
		flags:    commandLineFlags{dryRun: true},
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: terminal,
	})
	err := wrapper.runProfile()
	assert.NoError(t, err)
	assert.Equal(t, "", buffer.String())
}

func TestEnvProfileName(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "TestEnvProfileName")
	profile.RunBefore = []string{"echo profile name = $PROFILE_NAME"}

	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.NoError(t, err)
	assert.Equal(t, "profile name = TestEnvProfileName\ntest\n", strings.ReplaceAll(buffer.String(), "\r\n", "\n"))
}

func TestEnvProfileCommand(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	profile.RunBefore = []string{"echo profile command = $PROFILE_COMMAND"}

	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test-command",
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.NoError(t, err)
	assert.Equal(t, "profile command = test-command\ntest-command\n", strings.ReplaceAll(buffer.String(), "\r\n", "\n"))
}

func TestEnvError(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	profile.RunAfterFail = []string{"echo error: $ERROR_MESSAGE"}

	ctx := &Context{
		binary:   "exit",
		profile:  profile,
		command:  "1",
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.Error(t, err)
	assert.Equal(t, "error: 1 on profile 'name': exit status 1\n", strings.ReplaceAll(buffer.String(), "\r\n", "\n"))
}

func TestEnvErrorCommandLine(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	profile.RunAfterFail = []string{"echo cmd: $ERROR_COMMANDLINE"}

	ctx := &Context{
		binary:   "exit",
		profile:  profile,
		command:  "1",
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.Error(t, err)
	assert.Equal(t, "cmd: \"exit\" \"1\"\n", strings.ReplaceAll(buffer.String(), "\r\n", "\n"))
}

func TestEnvErrorExitCode(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	profile.RunAfterFail = []string{"echo exit-code: $ERROR_EXIT_CODE"}

	ctx := &Context{
		binary:   "exit",
		profile:  profile,
		command:  "5",
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.Error(t, err)
	assert.Equal(t, "exit-code: 5\n", strings.ReplaceAll(buffer.String(), "\r\n", "\n"))
}

func TestEnvStderr(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))
	profile := config.NewProfile(nil, "name")
	profile.RunAfterFail = []string{"echo stderr: $ERROR_STDERR"}

	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "command",
		request:  Request{arguments: []string{"--stderr", "error_message", "--exit", "1"}},
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.Error(t, err)
	assert.Equal(t, "stderr: error_message", strings.TrimSpace(strings.ReplaceAll(buffer.String(), "\r\n", "\n")))
}

func TestRunProfileWithSetPIDCallback(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Lock = filepath.Join(os.TempDir(), fmt.Sprintf("%s%d%d.tmp", "TestRunProfileWithSetPIDCallback", time.Now().UnixNano(), os.Getpid()))
	t.Logf("lockfile = %s", profile.Lock)
	ctx := &Context{
		binary:   "echo",
		profile:  profile,
		command:  "test",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runProfile()
	assert.NoError(t, err)
}

func TestInitializeNoError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runInitialize()
	require.NoError(t, err)
}

func TestInitializeWithError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "10"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runInitialize()
	require.Error(t, err)
}

func TestInitializeCopyNoError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Copy = &config.CopySection{InitializeCopyChunkerParams: maybe.False()}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runInitializeCopy()
	require.NoError(t, err)
}

func TestInitializeCopyWithError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Copy = &config.CopySection{InitializeCopyChunkerParams: maybe.False()}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "10"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runInitializeCopy()
	require.Error(t, err)
}

func TestCheckNoError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCheck()
	require.NoError(t, err)
}

func TestCheckWithError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "10"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCheck()
	require.Error(t, err)
}

func TestRetentionNoError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runRetention()
	require.NoError(t, err)
}

func TestRetentionWithError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "10"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runRetention()
	require.Error(t, err)
}

func TestBackupWithStreamSource(t *testing.T) {
	t.Parallel()

	expected := "---Backup-Content---"
	expectedInterruptedError := []string{
		"stdin-test on profile 'name': exit status 128",
		"stdin-test on profile 'name': signal: interrupt",
	}

	fillBufferCommand := func() (cmds []string) {
		cmd := "echo " + strings.Repeat("-", 240)
		for range 35 { // 35 * 240 = 8400 (buffer is 8192)
			cmds = append(cmds, cmd)
		}
		return
	}

	profileAndWrapper := func(*testing.T) (profile *config.Profile, wrapper *resticWrapper) {
		profile = config.NewProfile(nil, "name")
		profile.Backup = &config.BackupSection{}
		signals := make(chan os.Signal, 1)
		ctx := &Context{
			binary:   mockBinary,
			profile:  profile,
			command:  "stdin-test",
			sigChan:  signals,
			terminal: term.NewTerminal(),
		}
		wrapper = newResticWrapper(ctx)
		return
	}

	run := func(t *testing.T, wrapper *resticWrapper) (string, error) {
		t.Helper()
		file := path.Join(os.TempDir(), fmt.Sprintf("TestBackupWithStreamSource.%d.txt", rand.Int()))
		defer os.Remove(file)

		args := wrapper.moreArgs
		wrapper.moreArgs = append([]string{"--stdout-file=" + file}, args...)
		err := wrapper.runCommand("backup")
		wrapper.moreArgs = args
		if err != nil {
			return "", err
		}

		content, err := os.ReadFile(file)
		if wrapper.dryRun {
			require.Error(t, err, "mock was called")
			content = []byte{}
		} else {
			require.NoError(t, err, "mock was not called")
		}
		return string(content), nil
	}

	t.Run("ReadStdin", func(t *testing.T) {
		profile, wrapper := profileAndWrapper(t)
		profile.Backup.UseStdin = true
		wrapper.stdin = io.NopCloser(strings.NewReader(expected))

		content, err := run(t, wrapper)

		assert.NoError(t, err)
		assert.Equal(t, expected, content)
		assert.Nil(t, wrapper.stdin, "stdin must be set to nil when consumed")
	})

	t.Run("ReadStdinNotTwice", func(t *testing.T) {
		profile, wrapper := profileAndWrapper(t)
		profile.Backup.UseStdin = true
		require.NotNil(t, wrapper.stdin)
		wrapper.stdin = nil

		_, err := run(t, wrapper)

		assert.EqualError(t, err, "stdin-test on profile 'name': stdin was already consumed. cannot read it twice")
	})

	t.Run("ReadStreamSource", func(t *testing.T) {
		profile, wrapper := profileAndWrapper(t)
		profile.Backup.StdinCommand = []string{
			fmt.Sprintf("echo %s", expected),
			fmt.Sprintf("echo %s", expected),
			fmt.Sprintf("echo %s", expected),
		}
		profile.ResolveConfiguration()

		expectedResult := strings.Repeat(fmt.Sprintln(expected), 3)

		// can be retried, test multiple invocations
		for range 3 {
			content, err := run(t, wrapper)
			assert.NoError(t, err)
			assert.Equal(t, expectedResult, strings.ReplaceAll(content, "\r\n", "\n"))
		}
	})

	t.Run("StreamSourceReportsInitialError", func(t *testing.T) {
		profile, wrapper := profileAndWrapper(t)
		profile.Backup.StdinCommand = []string{"exit 2"}
		profile.ResolveConfiguration()

		_, err := run(t, wrapper)
		require.NotNil(t, err)
		assert.EqualError(t, err, "stdin-test on profile 'name': 'stdin-command' on profile 'name': exit status 2")
	})

	t.Run("StreamSourceWorksWithDryRun", func(t *testing.T) {
		profile, wrapper := profileAndWrapper(t)
		wrapper.dryRun = true
		profile.Backup.StdinCommand = []string{"exit 2"}
		profile.ResolveConfiguration()

		_, err := run(t, wrapper)
		assert.Nil(t, err)
	})

	t.Run("StreamSourceErrorSendsSIGINT", func(t *testing.T) {
		if platform.IsWindows() {
			t.Skip("signal handling is not supported on Windows")
		}
		profile, wrapper := profileAndWrapper(t)
		wrapper.moreArgs = []string{"--sleep", "15000"}

		profile.Backup.StdinCommand = append(fillBufferCommand(), "exit 2")
		profile.ResolveConfiguration()

		start := time.Now()
		_, err := run(t, wrapper)
		assert.Less(t, time.Since(start), time.Second*12, "timeout, interrupt not sent to restic")

		require.NotNil(t, err)
		assert.Contains(t, expectedInterruptedError, err.Error())
	})

	t.Run("CanTerminateStreamSource", func(t *testing.T) {
		if platform.IsWindows() {
			t.Skip("signal handling is not supported on Windows")
		}
		profile, wrapper := profileAndWrapper(t)
		profile.Backup.StdinCommand = append(fillBufferCommand(), mockBinary+" cmd --sleep 6000")
		profile.ResolveConfiguration()

		go func() {
			time.Sleep(500 * time.Millisecond)
			wrapper.sigChan <- os.Interrupt
		}()
		start := time.Now()
		_, err := run(t, wrapper)
		assert.Less(t, time.Since(start), time.Second*5, "timeout, interrupt not sent to stdin-command")

		require.NotNil(t, err)
		assert.Error(t, err)
		if err.Error() != "stdin-test on profile 'name': io: read/write on closed pipe" &&
			err.Error() != "stdin-test on profile 'name': signal: interrupt" &&
			err.Error() != "stdin-test on profile 'name': exit status 128" {
			t.Errorf("unexpected error: %s", err)
		}
	})
}

func TestBackupWithSuccess(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCommand("backup")
	require.NoError(t, err)
}

func TestBackupWithError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "1"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCommand("backup")
	require.Error(t, err)
}

func TestBackupWithResticLockFailureRetried(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		lockWait := constants.MinResticLockRetryDelay + time.Second
		lockMessage := "unable to create lock in backend: repository is already locked exclusively by PID 60485 on VM by user (UID 503, GID 23)" + platform.LineSeparator +
			"lock was created at 2023-09-24 15:29:57 (69.406ms ago)" + platform.LineSeparator +
			"storage ID c8a44e77" + platform.LineSeparator +
			"the `unlock` command can be used to remove stale locks" + platform.LineSeparator
		tempfile := filepath.Join(t.TempDir(), "TestBackupWithResticLockFailureRetried.txt")
		err := os.WriteFile(tempfile, []byte(lockMessage), 0o600)
		require.NoError(t, err)
		defer os.Remove(tempfile)

		sigChan := make(chan os.Signal, 1)
		global := &config.Global{
			ResticLockRetryAfter: lockWait,
		}
		profile := config.NewProfile(nil, "name")
		profile.Backup = &config.BackupSection{}
		ctx := &Context{
			global:   global,
			binary:   mockBinary,
			profile:  profile,
			command:  "",
			request:  Request{arguments: []string{"--stderr", "@" + tempfile, "--exit", "1"}},
			sigChan:  sigChan,
			terminal: term.NewTerminal(),
		}
		wrapper := newResticWrapper(ctx)
		wrapper.lockWait = &lockWait
		wrapper.startTime = time.Now()

		err = wrapper.runCommand("backup")
		assert.Error(t, err)
		assert.NotErrorIs(t, err, errInterrupt)
	})
}

func TestBackupWithResticLockFailureCancelled(t *testing.T) {
	t.Parallel()

	lockWait := constants.MinResticLockRetryDelay + time.Second
	lockMessage := "unable to create lock in backend: repository is already locked exclusively by PID 60485 on VM by user (UID 503, GID 23)" + platform.LineSeparator +
		"lock was created at 2023-09-24 15:29:57 (69.406ms ago)" + platform.LineSeparator +
		"storage ID c8a44e77" + platform.LineSeparator +
		"the `unlock` command can be used to remove stale locks" + platform.LineSeparator
	tempfile := filepath.Join(t.TempDir(), "TestBackupWithResticLockFailureCancelled.txt")
	err := os.WriteFile(tempfile, []byte(lockMessage), 0o600)
	require.NoError(t, err)
	defer os.Remove(tempfile)

	sigChan := make(chan os.Signal, 1)
	global := &config.Global{
		ResticLockRetryAfter: lockWait,
	}
	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{}
	ctx := &Context{
		global:   global,
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--stderr", "@" + tempfile, "--exit", "1"}},
		sigChan:  sigChan,
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	wrapper.lockWait = &lockWait
	wrapper.startTime = time.Now()

	timer := time.AfterFunc(1*time.Second, func() {
		sigChan <- os.Interrupt
	})
	defer timer.Stop()

	err = wrapper.runCommand("backup")
	assert.ErrorIs(t, err, errInterrupt)
}

func TestBackupWithNoConfiguration(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "1"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCommand("backup")
	require.Error(t, err)
}

func TestBackupWithNoConfigurationButStatusFile(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.StatusFile = "status.json"
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "1"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	wrapper.addProgress(status.NewProgress(profile, status.NewStatus("status.json")))
	err := wrapper.runCommand("backup")
	require.Error(t, err)
}

func TestBackupWithWarningAsError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "3"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCommand("backup")
	require.Error(t, err)
}

func TestBackupWithSupressedWarnings(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Backup = &config.BackupSection{NoErrorOnWarning: true}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		request:  Request{arguments: []string{"--exit", "3"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	err := wrapper.runCommand("backup")
	require.NoError(t, err)
}

// summaryCounter counts the restic commands that ran
type summaryCounter struct {
	count int
}

func (c *summaryCounter) Start(_ string)                                         {}
func (c *summaryCounter) Status(_ monitor.Status)                                {}
func (c *summaryCounter) Summary(_ string, _ monitor.Summary, _ string, _ error) { c.count++ }

func TestRunCommandRetryAfterFailure(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		command          string
		exitCode         int
		retry            int
		noErrorOnWarning bool
		expectedRuns     int
		expectError      bool
	}{
		{name: "success", command: constants.CommandBackup, exitCode: constants.ResticExitCodeSuccess, retry: 2, expectedRuns: 1},
		{name: "no retry by default", command: constants.CommandBackup, exitCode: constants.ResticExitCodeError, retry: 0, expectedRuns: 1, expectError: true},
		{name: "fatal error is retried", command: constants.CommandBackup, exitCode: constants.ResticExitCodeError, retry: 2, expectedRuns: 3, expectError: true},
		{name: "fatal error is retried in check", command: constants.CommandCheck, exitCode: constants.ResticExitCodeError, retry: 1, expectedRuns: 2, expectError: true},
		{name: "fatal error is retried in copy", command: constants.CommandCopy, exitCode: constants.ResticExitCodeError, retry: 1, expectedRuns: 2, expectError: true},
		{name: "go runtime error", command: constants.CommandBackup, exitCode: constants.ResticExitCodeGoRuntimeError, retry: 2, expectedRuns: 1, expectError: true},
		{name: "snapshot with unreadable files", command: constants.CommandBackup, exitCode: constants.ResticExitCodeWarning, retry: 2, expectedRuns: 1, expectError: true},
		{name: "snapshot with unreadable files and no-error-on-warning", command: constants.CommandBackup, exitCode: constants.ResticExitCodeWarning, retry: 2, noErrorOnWarning: true, expectedRuns: 1},
		{name: "repository does not exist", command: constants.CommandBackup, exitCode: constants.ResticExitCodeNoRepository, retry: 2, expectedRuns: 1, expectError: true},
		{name: "repository is locked", command: constants.CommandBackup, exitCode: constants.ResticExitCodeFailLockRepository, retry: 2, expectedRuns: 1, expectError: true},
		{name: "wrong password", command: constants.CommandBackup, exitCode: constants.ResticExitCodeWrongPassword, retry: 2, expectedRuns: 1, expectError: true},
		{name: "interrupted", command: constants.CommandBackup, exitCode: constants.ResticExitCodeInterrupted, retry: 2, expectedRuns: 1, expectError: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				profile := config.NewProfile(nil, "name")
				profile.Backup = &config.BackupSection{NoErrorOnWarning: testCase.noErrorOnWarning}
				profile.Backup.Retry = testCase.retry
				profile.Check = &config.GenericSectionWithSchedule{}
				profile.Check.Retry = testCase.retry
				profile.Copy = &config.CopySection{}
				profile.Copy.Retry = testCase.retry

				ctx := &Context{
					binary:   mockBinary,
					profile:  profile,
					command:  testCase.command,
					request:  Request{arguments: []string{"--exit", strconv.Itoa(testCase.exitCode)}},
					sigChan:  make(chan os.Signal, 1),
					terminal: term.NewTerminal(),
				}
				counter := &summaryCounter{}
				wrapper := newResticWrapper(ctx)
				wrapper.addProgress(counter)

				err := wrapper.runCommand(testCase.command)
				if testCase.expectError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, testCase.expectedRuns, counter.count)
			})
		})
	}
}

func TestRunCommandRetryAfterFailureWaits(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		profile := config.NewProfile(nil, "name")
		profile.Backup = &config.BackupSection{}
		profile.Backup.Retry = 2
		profile.Backup.RetryWait = maybe.SetDuration(30 * time.Second)

		ctx := &Context{
			binary:   mockBinary,
			profile:  profile,
			command:  constants.CommandBackup,
			request:  Request{arguments: []string{"--exit", "1"}},
			sigChan:  make(chan os.Signal, 1),
			terminal: term.NewTerminal(),
		}
		wrapper := newResticWrapper(ctx)

		start := time.Now()
		err := wrapper.runCommand(constants.CommandBackup)
		require.Error(t, err)
		assert.Equal(t, 60*time.Second, time.Since(start).Truncate(time.Second))
	})
}

func TestRunCommandRetryAfterFailureCancelled(t *testing.T) {
	t.Parallel()

	sigChan := make(chan os.Signal, 1)
	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{}
	profile.Backup.Retry = 2

	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  constants.CommandBackup,
		request:  Request{arguments: []string{"--exit", "1"}},
		sigChan:  sigChan,
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)

	timer := time.AfterFunc(1*time.Second, func() {
		sigChan <- os.Interrupt
	})
	defer timer.Stop()

	err := wrapper.runCommand(constants.CommandBackup)
	assert.ErrorIs(t, err, errInterrupt)
}

func TestRunCommandNoRetryAfterLockFailure(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{}
	profile.Backup.Retry = 2

	wrapper := newResticWrapper(&Context{
		binary:   mockBinary,
		profile:  profile,
		command:  constants.CommandBackup,
		terminal: term.NewTerminal(),
	})

	mockOutput := mocks.NewOutputAnalysis(t)
	mockOutput.EXPECT().ContainsRemoteLockFailure().Return(true)

	exitErr := exec.CommandContext(t.Context(), mockBinary, "backup", "--exit", "1").Run()
	require.Error(t, exitErr)

	// a lock failure is left to "retry-lock" and "lock-wait"
	retry, err := wrapper.canRetryAfterFailure(constants.CommandBackup, exitErr, monitor.Summary{OutputAnalysis: mockOutput}, 0)
	assert.False(t, retry)
	assert.NoError(t, err)
}

func TestRunCommandNoRetryAfterStdinConsumed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		profile := config.NewProfile(nil, "name")
		profile.Backup = &config.BackupSection{UseStdin: true}
		profile.Backup.Retry = 2

		ctx := &Context{
			binary:   mockBinary,
			profile:  profile,
			command:  constants.CommandBackup,
			request:  Request{arguments: []string{"--stdin", "--exit", "1"}},
			sigChan:  make(chan os.Signal, 1),
			terminal: term.NewTerminal(),
		}
		counter := &summaryCounter{}
		wrapper := newResticWrapper(ctx)
		wrapper.stdin = io.NopCloser(strings.NewReader("content"))
		wrapper.addProgress(counter)

		start := time.Now()
		err := wrapper.runCommand(constants.CommandBackup)
		// the error comes from restic, not from reading stdin a second time
		assert.EqualError(t, err, "backup on profile 'name': exit status 1")
		assert.Equal(t, 1, counter.count)
		// and no "retry-wait" before giving up
		assert.Zero(t, time.Since(start))
	})
}

func TestRunCommandRetryAfterFailureWithStdinCommand(t *testing.T) {
	t.Parallel()

	// not in a synctest bubble: "stdin-command" registers a signal channel
	profile := config.NewProfile(nil, "name")
	profile.Backup = &config.BackupSection{StdinCommand: []string{"echo content"}}
	profile.Backup.Retry = 2
	profile.Backup.RetryWait = maybe.SetDuration(time.Millisecond)
	profile.ResolveConfiguration()

	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  constants.CommandBackup,
		request:  Request{arguments: []string{"--stdin", "--exit", "1"}},
		sigChan:  make(chan os.Signal, 1),
		terminal: term.NewTerminal(),
	}
	counter := &summaryCounter{}
	wrapper := newResticWrapper(ctx)
	wrapper.addProgress(counter)

	err := wrapper.runCommand(constants.CommandBackup)
	assert.EqualError(t, err, "backup on profile 'name': exit status 1")
	assert.Equal(t, 3, counter.count)
}

func TestRunCommandRetryWaitIsNotLockWait(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		lockWait := 5 * time.Minute
		profile := config.NewProfile(nil, "name")
		profile.Backup = &config.BackupSection{}
		profile.Backup.Retry = 1
		profile.Backup.RetryWait = maybe.SetDuration(10 * time.Minute)

		ctx := &Context{
			global:   &config.Global{ResticLockRetryAfter: constants.MinResticLockRetryDelay},
			binary:   mockBinary,
			profile:  profile,
			command:  constants.CommandBackup,
			request:  Request{arguments: []string{"--exit", "1"}},
			sigChan:  make(chan os.Signal, 1),
			terminal: term.NewTerminal(),
		}
		wrapper := newResticWrapper(ctx)
		wrapper.lockWait = &lockWait
		wrapper.startTime = time.Now()

		err := wrapper.runCommand(constants.CommandBackup)
		require.Error(t, err)

		// the 10 minutes of "retry-wait" are not taken from "lock-wait"
		remaining, enabled := wrapper.remainingLockRetryTime()
		assert.True(t, enabled)
		assert.Equal(t, lockWait, remaining)
	})
}

func TestRunShellCommands(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Backup = &config.BackupSection{}
	profile.Check = &config.GenericSectionWithSchedule{}
	profile.Copy = &config.CopySection{}
	profile.Forget = &config.GenericSectionWithSchedule{}
	profile.Init = &config.InitSection{}
	profile.Prune = &config.GenericSectionWithSchedule{}
	for name := range profile.OtherSections {
		profile.OtherSections[name] = new(config.GenericSection)
	}

	sections := make(map[string]*config.RunShellCommandsSection)
	for name, s := range config.GetDeclaredSectionsWith[config.RunShellCommands](profile) {
		sections[name] = s.GetRunShellCommands()
	}
	require.Greater(t, len(sections), 10)

	for command, section := range sections {
		t.Run(fmt.Sprintf("run-before '%s'", command), func(t *testing.T) {
			section.RunBefore = []string{"exit 2"}
			ctx := &Context{
				binary:   mockBinary,
				profile:  profile,
				command:  command,
				terminal: term.NewTerminal(),
			}
			wrapper := newResticWrapper(ctx)
			err := wrapper.runProfile()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "exit status 2")

			section.RunBefore = []string{""}
			wrapper = newResticWrapper(ctx)
			err = wrapper.runProfile()
			require.NoError(t, err)
		})

		t.Run(fmt.Sprintf("run-after '%s'", command), func(t *testing.T) {
			section.RunAfter = []string{"exit 2"}
			ctx := &Context{
				binary:   mockBinary,
				profile:  profile,
				command:  command,
				terminal: term.NewTerminal(),
			}
			wrapper := newResticWrapper(ctx)
			err := wrapper.runProfile()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "exit status 2")

			section.RunAfter = []string{""}
			wrapper = newResticWrapper(ctx)
			err = wrapper.runProfile()
			require.NoError(t, err)
		})
	}
}

func TestRunStreamErrorHandler(t *testing.T) {
	buffer := new(bytes.Buffer)
	terminal := term.NewTerminal(term.WithStdout(buffer))

	errorCommand := `echo "detected error in $PROFILE_COMMAND"`

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Backup = &config.BackupSection{}
	profile.StreamError = []config.StreamErrorSection{{Pattern: ".+error-line.+", Run: errorCommand}}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "backup",
		request:  Request{arguments: []string{"--stderr", "--error-line--"}},
		terminal: terminal,
	}
	wrapper := newResticWrapper(ctx)

	err := wrapper.runProfile()
	require.NoError(t, err)
	assert.Contains(t, buffer.String(), "detected error in backup")
}

func TestRunStreamErrorHandlerDoesNotBreakCommand(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Backup = &config.BackupSection{}
	profile.StreamError = []config.StreamErrorSection{{Pattern: ".+error-line.+", Run: "exit 1"}}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "backup",
		request:  Request{arguments: []string{"--stderr", "--error-line--"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)

	err := wrapper.runProfile()
	require.NoError(t, err)
}

func TestStreamErrorHandlerWithInvalidRegex(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Backup = &config.BackupSection{}
	profile.StreamError = []config.StreamErrorSection{{Pattern: "(", Run: "echo pass"}}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "backup",
		request:  Request{arguments: []string{}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)

	err := wrapper.runProfile()
	assert.EqualError(t, err, "backup on profile 'name': stream error callback: echo pass failed to register (: error parsing regexp: missing closing ): `(`")
}

func TestCanRetryAfterErrorDontFailWhenNoOutputAnalysis(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "backup",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	summary := monitor.Summary{}
	retry, err := wrapper.canRetryAfterError("backup", summary)
	assert.False(t, retry)
	assert.NoError(t, err)
}

func TestCanRetryAfterRemoteStaleLockFailure(t *testing.T) {
	t.Parallel()

	lockedSince := time.Duration(0)
	mockOutput := mocks.NewOutputAnalysis(t)
	mockOutput.EXPECT().ContainsRemoteLockFailure().Return(true)
	mockOutput.EXPECT().GetRemoteLockedSince().RunAndReturn(func() (time.Duration, bool) { return lockedSince, lockedSince > 0 })

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Repository = config.NewConfidentialValue("my-repo")
	profile.ForceLock = true
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "backup",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	wrapper.startTime = time.Now()
	wrapper.global.ResticStaleLockAge = 0 // disable stale lock handling

	// No retry when no stale remote-lock failure
	assert.True(t, mockOutput.ContainsRemoteLockFailure())
	retry, sleep := wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	// Ignores stale lock when disabled
	lockedSince = constants.MinResticStaleLockAge
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	// Ignores non-stale lock
	lockedSince = constants.MinResticStaleLockAge - time.Nanosecond
	wrapper.global.ResticStaleLockAge = time.Millisecond
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	// Unlocks stale lock
	lockedSince = constants.MinResticStaleLockAge
	assert.False(t, wrapper.doneTryUnlock)
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.True(t, retry)
	assert.Equal(t, time.Duration(0), sleep)
	assert.True(t, wrapper.doneTryUnlock)

	// Unlock is run only once
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	// Unlock is not run when ForceLock is disabled
	wrapper.doneTryUnlock = false
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.True(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	profile.ForceLock = false
	wrapper.doneTryUnlock = false
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)
}

func TestCanRetryAfterRemoteLockFailure(t *testing.T) {
	t.Parallel()

	lockFailure := false
	mockOutput := mocks.NewOutputAnalysis(t)
	mockOutput.EXPECT().ContainsRemoteLockFailure().RunAndReturn(func() bool { return lockFailure })
	mockOutput.EXPECT().GetRemoteLockedBy().Return(t.Name(), true)
	mockOutput.EXPECT().GetRemoteLockedSince().Return(5*time.Minute, true)

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Repository = config.NewConfidentialValue("my-repo")
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "backup",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	wrapper.startTime = time.Now()
	wrapper.global.ResticLockRetryAfter = 0 // disable remote lock retry

	// No retry when no remote-lock failure
	assert.False(t, mockOutput.ContainsRemoteLockFailure())
	retry, sleep := wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	// No retry when lockWait is nil
	lockFailure = true
	assert.True(t, mockOutput.ContainsRemoteLockFailure())
	retry, _ = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)

	// No retry when disabled
	wrapper.maxWaitOnLock(constants.MinResticLockRetryDelay + 500*time.Millisecond)
	retry, _ = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)

	// No retry when no time left
	wrapper.maxWaitOnLock(constants.MinResticLockRetryDelay - time.Nanosecond)
	wrapper.global.ResticLockRetryAfter = constants.MinResticLockRetryDelay // enable remote lock retry
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.False(t, retry)
	assert.Equal(t, time.Duration(0), sleep)

	// Retry is acceptable when there is enough remaining time for the delay (ResticLockRetryAfter)
	wrapper.maxWaitOnLock(constants.MinResticLockRetryDelay + 500*time.Millisecond)
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.True(t, retry)
	assert.Equal(t, constants.MinResticLockRetryDelay, sleep)

	wrapper.maxWaitOnLock(constants.MaxResticLockRetryDelay + 500*time.Millisecond)
	wrapper.global.ResticLockRetryAfter = 2 * constants.MaxResticLockRetryDelay
	retry, sleep = wrapper.canRetryAfterRemoteLockFailure(mockOutput)
	assert.True(t, retry)
	assert.Equal(t, constants.MaxResticLockRetryDelay, sleep)
}

func TestCanUseResticLockRetry(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Repository = config.NewConfidentialValue("my-repo")
	emptyArgs := shell.NewArgs()
	argMatcher := regexp.MustCompile(".*retry-lock.*").MatchString

	getWrapper := func() *resticWrapper {
		wrapper := newResticWrapper(&Context{
			flags:    commandLineFlags{dryRun: true},
			binary:   "restic",
			profile:  profile,
			command:  constants.CommandBackup,
			terminal: term.NewTerminal(),
		})
		wrapper.startTime = time.Now()
		wrapper.global.ResticLockRetryAfter = 1 * time.Minute
		wrapper.global.ResticVersion = "0.16"
		return wrapper
	}

	t.Run("SubtractsResticLockRetryAfter", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.maxWaitOnLock(10*time.Minute + 30*time.Second)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.Contains(t, command.args, "--retry-lock=9m")
	})

	t.Run("SubtractsRemainingTime", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.maxWaitOnLock(10*time.Minute + 30*time.Second)
		wrapper.executionTime = 3 * time.Minute
		wrapper.startTime = wrapper.startTime.Add(-5 * time.Minute) // 2 minutes for locks, 3 minutes for execution
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.Contains(t, command.args, "--retry-lock=7m")
	})

	t.Run("10MinutesIsMax", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.maxWaitOnLock(10 * constants.MaxResticLockRetryTimeArgument)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.Contains(t, command.args, "--retry-lock=10m")
	})

	t.Run("1MinuteIsMin", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.maxWaitOnLock(2*time.Minute + 30*time.Second)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.Contains(t, command.args, "--retry-lock=1m")
		assert.True(t, slices.ContainsFunc(command.args, argMatcher))

		wrapper.maxWaitOnLock(2 * time.Minute)
		command = wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.False(t, slices.ContainsFunc(command.args, argMatcher))
	})

	t.Run("NotAddedInRestic15", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.global.ResticVersion = "0.15"
		wrapper.maxWaitOnLock(30 * time.Minute)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.False(t, slices.ContainsFunc(command.args, argMatcher))
	})

	t.Run("NotAddedWithoutFilter", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.global.FilterResticFlags = false
		wrapper.maxWaitOnLock(30 * time.Minute)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.False(t, slices.ContainsFunc(command.args, argMatcher))
	})

	t.Run("NotOverwritingAlreadyProvided", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.moreArgs = []string{"--retry-lock", "25m"}
		wrapper.maxWaitOnLock(30 * time.Minute)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.Subset(t, command.args, wrapper.moreArgs)
		assert.NotContains(t, command.args, "--retry-lock=10m")
	})

	t.Run("Regression-WorksWithExtraValues", func(t *testing.T) {
		wrapper := getWrapper()
		wrapper.moreArgs = []string{"/some/path", "some-other-option"}
		wrapper.maxWaitOnLock(30 * time.Minute)
		command := wrapper.prepareCommand(constants.CommandBackup, emptyArgs, true)
		assert.Subset(t, command.args, wrapper.moreArgs)
		assert.Contains(t, command.args, "--retry-lock=10m")
	})
}

func TestLocksAndLockWait(t *testing.T) {
	profile := config.NewProfile(nil, "name")
	profile.Lock = filepath.Join(os.TempDir(), fmt.Sprintf("%s%d%d.tmp", "TestLockWait", time.Now().UnixNano(), os.Getpid()))
	defer os.Remove(profile.Lock)

	terminal := term.NewTerminal()

	ctx1 := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  constants.CommandBackup,
		request:  Request{arguments: []string{"--sleep", "1500"}},
		terminal: terminal,
	}
	ctx2 := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  constants.CommandBackup,
		terminal: terminal,
	}
	ctx3 := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  constants.CommandBackup,
		terminal: terminal,
	}
	w1 := newResticWrapper(ctx1)
	w2 := newResticWrapper(ctx2)
	w3 := newResticWrapper(ctx3)

	assertIsLockError := func(err error) bool {
		return err != nil && strings.HasPrefix(err.Error(), "another process is already running this profile")
	}

	// Setup 2 processes (w1, w2), one that locks and one that fails on the lock
	{
		w1Chan := make(chan bool, 1)
		defer func() { <-w1Chan }()

		go func() {
			for retries := 2; retries >= 0; retries-- {
				if err := w1.runProfile(); err == nil {
					break
				} else if retries == 0 || !assertIsLockError(err) {
					assert.NoError(t, err, "TestLockWait-w1")
				}
			}
			w1Chan <- true
		}()

		for i := 10; i >= 0; i++ {
			time.Sleep(20 * time.Millisecond)
			if err := w2.runProfile(); assertIsLockError(err) {
				break
			}
			if i == 0 {
				assert.Fail(t, "Did not wait on lock file")
			}
		}
	}

	// W2: Run produces lock failure
	assertIsLockError(w2.runProfile())

	// W3: Ignore lock can run despite the lock
	w3.ignoreLock()
	assert.NoError(t, w3.runProfile())

	// W2: Too little lock wait produces lock failure
	w2.maxWaitOnLock(100 * time.Millisecond)
	assertIsLockError(w2.runProfile())

	// W2: Succeeds to wait when lockWait is large enough
	w2.maxWaitOnLock(2 * time.Second)
	assert.NoError(t, w2.runProfile())
}

func TestGetContext(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "TestProfile")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "TestCommand",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)
	hookCtx := wrapper.getContext()
	assert.Equal(t, "TestProfile", hookCtx.ProfileName)
	assert.Equal(t, "TestCommand", hookCtx.ProfileCommand)
	assert.Equal(t, "", hookCtx.Error.Message)
	assert.Equal(t, "", hookCtx.Error.ExitCode)
	assert.Equal(t, "", hookCtx.Error.CommandLine)
	assert.Equal(t, "", hookCtx.Error.Stderr)
}

func TestGetContextWithError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "TestProfile")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "TestCommand",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)
	hookCtx := wrapper.getContextWithError(nil)
	assert.Equal(t, "TestProfile", hookCtx.ProfileName)
	assert.Equal(t, "TestCommand", hookCtx.ProfileCommand)
	assert.Equal(t, "", hookCtx.Error.Message)
	assert.Equal(t, "", hookCtx.Error.ExitCode)
	assert.Equal(t, "", hookCtx.Error.CommandLine)
	assert.Equal(t, "", hookCtx.Error.Stderr)
}

func TestGetErrorContext(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)
	hookCtx := wrapper.getErrorContext(nil)
	assert.Equal(t, "", hookCtx.Message)
	assert.Equal(t, "", hookCtx.ExitCode)
	assert.Equal(t, "", hookCtx.CommandLine)
	assert.Equal(t, "", hookCtx.Stderr)
}

func TestGetErrorContextWithStandardError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)
	hookCtx := wrapper.getErrorContext(errors.New("test error message 1"))
	assert.Equal(t, "test error message 1", hookCtx.Message)
	assert.Equal(t, "", hookCtx.ExitCode)
	assert.Equal(t, "", hookCtx.CommandLine)
	assert.Equal(t, "", hookCtx.Stderr)
}

func TestGetErrorContextWithCommandError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)

	def := shellCommandDefinition{
		command:    "command",
		args:       []string{"arg1"},
		publicArgs: []string{"publicArg1"},
	}
	hookCtx := wrapper.getErrorContext(newCommandError(def, "stderr", errors.New("test error message 2")))
	assert.Equal(t, "test error message 2", hookCtx.Message)
	assert.Equal(t, "-1", hookCtx.ExitCode)
	assert.Equal(t, "\"command\" \"publicArg1\"", hookCtx.CommandLine)
	assert.Equal(t, "stderr", hookCtx.Stderr)
}

func TestGetProfileEnvironment(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "TestProfile")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "TestCommand",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)

	env := wrapper.getProfileEnvironment()
	assert.ElementsMatch(t, []string{"PROFILE_NAME=TestProfile", "PROFILE_COMMAND=TestCommand"}, env)
}

func TestGetFailEnvironmentNoError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)

	env := wrapper.getFailEnvironment(nil)
	assert.Empty(t, env)
}

func TestGetFailEnvironmentWithStandardError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)

	env := wrapper.getFailEnvironment(errors.New("test error message 3"))
	assert.ElementsMatch(t, []string{"ERROR=test error message 3", "ERROR_MESSAGE=test error message 3"}, env)
}

func TestGetFailEnvironmentWithCommandError(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "")
	ctx := &Context{
		binary:  "",
		profile: profile,
		command: "",
	}
	wrapper := newResticWrapper(ctx)
	require.NotNil(t, wrapper)

	def := shellCommandDefinition{
		command:    "command",
		args:       []string{"arg1"},
		publicArgs: []string{"publicArg1"},
	}
	env := wrapper.getFailEnvironment(newCommandError(def, "stderr", errors.New("test error message 4")))
	assert.ElementsMatch(t, []string{
		"ERROR=test error message 4",
		"ERROR_MESSAGE=test error message 4",
		"ERROR_COMMANDLINE=\"command\" \"publicArg1\"",
		"ERROR_EXIT_CODE=-1",
		"ERROR_STDERR=stderr",
		"RESTIC_STDERR=stderr",
	}, env)
}

func popUntilPrefix(prefix string, log *clog.MemoryHandler) (line string) {
	for !strings.HasPrefix(line, prefix) && len(log.Logs()) > 0 {
		line = log.Pop()
	}
	return
}

func TestRunInitCopyCommand(t *testing.T) {
	makeProfile := func(copyChunkerParams maybe.Bool, resticVersion string) (p *config.Profile) {
		p = &config.Profile{
			Name:         "profile",
			Repository:   config.NewConfidentialValue("repo_origin"),
			PasswordFile: "password_origin",
			Copy: &config.CopySection{
				InitializeCopyChunkerParams: copyChunkerParams,
				ToRepository:                config.NewConfidentialValue("repo_copy"),
				ToPasswordFile:              "password_copy",
			},
		}
		require.NoError(t, p.SetResticVersion(resticVersion))
		return p
	}

	testCases := []struct {
		profile      *config.Profile
		expectedInit string
		expectedCopy string
	}{
		{
			profile:      makeProfile(maybe.True(), "0.13"),
			expectedInit: "dry-run: test init --copy-chunker-params --password-file=password_copy --password-file2=password_origin --repo=repo_copy --repo2=repo_origin",
			expectedCopy: "dry-run: test copy --password-file=password_origin --password-file2=password_copy --repo=repo_origin --repo2=repo_copy",
		},
		{
			profile:      makeProfile(maybe.False(), "0.13"),
			expectedInit: "dry-run: test init --password-file=password_copy --repo=repo_copy",
			expectedCopy: "dry-run: test copy --password-file=password_origin --password-file2=password_copy --repo=repo_origin --repo2=repo_copy",
		},
		{
			profile:      makeProfile(maybe.True(), "0.14"),
			expectedInit: "dry-run: test init --copy-chunker-params --from-password-file=password_origin --from-repo=repo_origin --password-file=password_copy --repo=repo_copy",
			expectedCopy: "dry-run: test copy --from-password-file=password_origin --from-repo=repo_origin --password-file=password_copy --repo=repo_copy",
		},
		{
			profile:      makeProfile(maybe.False(), "0.14"),
			expectedInit: "dry-run: test init --password-file=password_copy --repo=repo_copy",
			expectedCopy: "dry-run: test copy --from-password-file=password_origin --from-repo=repo_origin --password-file=password_copy --repo=repo_copy",
		},
	}

	for i, testCase := range testCases {
		t.Run(fmt.Sprintf("%d", i), func(t *testing.T) {
			// We use the logger to run our test. It kind of sucks but does the job without having to tweak
			// the code to send the command line parameters somewhere
			defaultLogger := clog.GetDefaultLogger()
			mem := clog.NewMemoryHandler()
			clog.SetDefaultLogger(clog.NewLogger(mem))
			defer clog.SetDefaultLogger(defaultLogger)

			wrapper := newResticWrapper(&Context{
				flags:    commandLineFlags{dryRun: true},
				global:   config.NewGlobal(),
				binary:   "test",
				profile:  testCase.profile,
				command:  "copy",
				terminal: term.NewTerminal(),
			})
			// 1. run init command with copy profile
			err := wrapper.runInitializeCopy()
			require.NoError(t, err)

			assert.Equal(t, testCase.expectedInit, popUntilPrefix("dry-run:", mem))

			// 2. run copy command
			err = wrapper.runCommand(constants.CommandCopy)
			require.NoError(t, err)

			// the latest message is saying the profile is finished
			assert.Equal(t, testCase.expectedCopy, popUntilPrefix("dry-run:", mem))
		})
	}
}

func TestCopyNoSnapshot(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Copy = &config.CopySection{}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	args := shell.NewArgs()
	cmd := wrapper.prepareCommand("copy", args, false)
	assert.Equal(t, []string{"copy"}, cmd.args)
}

func TestCopySnapshot(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "name")
	profile.Copy = &config.CopySection{Snapshots: []string{"snapshot1", "snapshot2"}}
	ctx := &Context{
		binary:   mockBinary,
		profile:  profile,
		command:  "",
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	args := shell.NewArgs()
	cmd := wrapper.prepareCommand("copy", args, false)
	assert.Equal(t, []string{"copy", "snapshot1", "snapshot2"}, cmd.args)
}

func TestRunUnlockWithCommandLineFlags(t *testing.T) {
	t.Parallel()

	profile := config.NewProfile(&config.Config{}, "TestProfile")
	ctx := &Context{
		binary:   "restic",
		profile:  profile,
		command:  constants.CommandForget,
		request:  Request{arguments: []string{"some-string", "--some-flag", "-n"}},
		terminal: term.NewTerminal(),
	}
	wrapper := newResticWrapper(ctx)
	args := profile.GetCommandFlags(constants.CommandUnlock)
	cmd := wrapper.prepareCommand(constants.CommandUnlock, args, false)
	assert.Equal(t, []string{"unlock"}, cmd.args)
}

func TestRunnerWithBeforeAndAfter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                string
		ctx                 *Context
		commands            config.RunShellCommandsSection
		command             string
		action              func() error
		returnErrorContains string
	}{
		{
			name: "no before, no after, action succeeded",
			ctx: &Context{
				profile:  config.NewProfile(&config.Config{}, "name"),
				terminal: term.NewTerminal(),
			},
			action: func() error {
				return nil
			},
		},
		{
			name: "before and after, action succeeded",
			ctx: &Context{
				profile:  config.NewProfile(&config.Config{}, "name"),
				terminal: term.NewTerminal(),
			},
			commands: config.RunShellCommandsSection{
				RunBefore: []string{"echo before"},
				RunAfter:  []string{"echo after"},
			},
			action: func() error {
				return nil
			},
		},
		{
			name: "before and action succeeded, after failed",
			ctx: &Context{
				profile:  config.NewProfile(&config.Config{}, "name"),
				terminal: term.NewTerminal(),
			},
			commands: config.RunShellCommandsSection{
				RunBefore: []string{"echo before"},
				RunAfter:  []string{"exit 1"},
			},
			action: func() error {
				return nil
			},
			returnErrorContains: "run-after",
		},
		{
			name: "before succeeded, action failed",
			ctx: &Context{
				profile:  config.NewProfile(&config.Config{}, "name"),
				terminal: term.NewTerminal(),
			},
			commands: config.RunShellCommandsSection{
				RunBefore: []string{"echo before"},
				RunAfter:  []string{"exit 1"},
			},
			action: func() error {
				return errors.New("action failed")
			},
			returnErrorContains: "action failed",
		},
		{
			name: "before failed",
			ctx: &Context{
				profile:  config.NewProfile(&config.Config{}, "name"),
				terminal: term.NewTerminal(),
			},
			commands: config.RunShellCommandsSection{
				RunBefore: []string{"exit 1"},
				RunAfter:  []string{"echo after"},
			},
			action: func() error {
				t.Error("this action should not have been called")
				return nil
			},
			returnErrorContains: "run-before",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := newResticWrapper(tt.ctx)
			runner := r.runnerWithBeforeAndAfter(tt.commands, tt.command, tt.action)
			err := runner()
			if tt.returnErrorContains != "" {
				t.Log(err)
				assert.ErrorContains(t, err, tt.returnErrorContains)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestDumpBinaryOutputToStdout(t *testing.T) {
	// dump output mimicking a gzip stream: escape bytes must not be mistaken for ANSI sequences
	data := []byte{0x1f, 0x8b, 0x08, 0x1b, '[', '3', '1', 'm', 0x00, 0x1b, 0xff, 0x1b}
	stdout := new(bytes.Buffer)
	stderr := new(bytes.Buffer)
	// same terminal options as main() for the dump command
	terminal := term.NewTerminal(term.WithStdout(stdout), term.WithStderr(stderr), term.WithPrintToStderr())
	wrapper := newResticWrapper(&Context{
		binary:   mockBinary,
		profile:  config.NewProfile(nil, "name"),
		command:  constants.CommandDump,
		terminal: terminal,
	})

	args := shell.NewArgs()
	args.AddArg(shell.NewArg("--stdin", shell.ArgConfigEscape))
	rCommand := wrapper.prepareCommand(constants.CommandDump, args, false)
	rCommand.stdin = io.NopCloser(bytes.NewReader(data))
	_, _, err := runShellCommand(rCommand)
	require.NoError(t, err, stderr.String())

	assert.Equal(t, data, stdout.Bytes())
	assert.Empty(t, stderr.Bytes())
}
