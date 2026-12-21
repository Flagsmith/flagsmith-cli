package detach

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// helperOut, when set, makes the test binary a helper process for
// TestStartRunsTheChild: it records what it was started with, and exits.
const helperOut = "DETACH_TEST_HELPER_OUT"

func TestMain(m *testing.M) {
	if out := os.Getenv(helperOut); out != "" {
		wd, _ := os.Getwd()
		_ = os.WriteFile(out+".tmp", []byte(strings.Join(append([]string{wd}, os.Args[1:]...), "\n")), 0o600)
		_ = os.Rename(out+".tmp", out)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestStartRunsTheChild(t *testing.T) {
	// Given
	out := filepath.Join(t.TempDir(), "started")
	t.Setenv(helperOut, out)

	// When
	require.NoError(t, Start("-test.run=^$", "self", "flag", "refresh", "--background"))

	// Then
	var raw []byte
	require.Eventually(t, func() bool {
		var err error
		raw, err = os.ReadFile(out)
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "the child never ran")
	lines := strings.Split(string(raw), "\n")
	assert.Equal(t, []string{"-test.run=^$", "self", "flag", "refresh", "--background"}, lines[1:])
	wantDir, err := filepath.EvalSymlinks(os.TempDir())
	require.NoError(t, err)
	gotDir, err := filepath.EvalSymlinks(lines[0])
	require.NoError(t, err)
	assert.Equal(t, wantDir, gotDir, "the child runs in the temp directory")
}
