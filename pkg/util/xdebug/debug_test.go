package xdebug

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() { os.Stdout = old }()

	fn()
	require.NoError(t, w.Close())
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	return string(data)
}

func TestIsDevelopmentMode(t *testing.T) {
	oldDev, oldTesting := isDevelopmentMode, isTestingMode
	t.Cleanup(func() {
		isDevelopmentMode, isTestingMode = oldDev, oldTesting
	})

	isDevelopmentMode, isTestingMode = false, false
	assert.False(t, IsDevelopmentMode())

	isDevelopmentMode, isTestingMode = true, false
	assert.True(t, IsDevelopmentMode())

	isDevelopmentMode, isTestingMode = false, true
	assert.True(t, IsDevelopmentMode())

	isDevelopmentMode, isTestingMode = true, true
	assert.True(t, IsDevelopmentMode())
}

func TestIsTestingMode(t *testing.T) {
	// 在 go test 下 test.v 参数存在，应返回 true。
	assert.True(t, IsTestingMode())
}

func TestIfPanic(t *testing.T) {
	assert.NotPanics(t, func() { IfPanic(nil) })

	sentinel := errors.New("panic error")
	assert.PanicsWithValue(t, sentinel, func() { IfPanic(sentinel) })
}

func TestPrettyJsonByteAndDebugBytes(t *testing.T) {
	obj := map[string]any{"name": "jupiter", "count": 1}

	out := PrettyJsonByte(obj)
	assert.Contains(t, out, `"name"`)
	assert.Contains(t, out, "jupiter")
	assert.Contains(t, out, "count")

	raw := DebugBytes(obj)
	assert.Contains(t, raw, `"name"`)
	assert.Contains(t, raw, "jupiter")
}

func TestPrintFunctionsInDevelopmentMode(t *testing.T) {
	oldDev, oldTesting := isDevelopmentMode, isTestingMode
	t.Cleanup(func() {
		isDevelopmentMode, isTestingMode = oldDev, oldTesting
	})
	isDevelopmentMode, isTestingMode = true, true

	out := captureStdout(t, func() { PrettyJsonPrint("greeting", map[string]string{"hello": "world"}) })
	assert.Contains(t, out, "greeting")
	assert.Contains(t, out, "hello")

	out = captureStdout(t, func() { PrintObject("obj", map[string]string{"k": "v"}) })
	assert.Contains(t, out, "obj")
	assert.Contains(t, out, "k")

	out = captureStdout(t, func() { PrintKV("key", "value") })
	assert.Contains(t, out, "key")
	assert.Contains(t, out, "value")

	out = captureStdout(t, func() { PrintKVWithPrefix("svc", "key", "value") })
	assert.Contains(t, out, "svc")
	assert.Contains(t, out, "key")
	assert.Contains(t, out, "value")

	out = captureStdout(t, func() { PrintMap(map[string]any{"alpha": 1}) })
	assert.Contains(t, out, "alpha")
	assert.Contains(t, out, "1")
}

func TestPrintFunctionsSkippedWhenNotDevelopment(t *testing.T) {
	oldDev, oldTesting := isDevelopmentMode, isTestingMode
	t.Cleanup(func() {
		isDevelopmentMode, isTestingMode = oldDev, oldTesting
	})
	isDevelopmentMode, isTestingMode = false, false

	out := captureStdout(t, func() { PrettyJsonPrint("greeting", map[string]string{"hello": "world"}) })
	assert.Empty(t, out)

	out = captureStdout(t, func() { PrintObject("obj", map[string]string{"k": "v"}) })
	assert.Empty(t, out)

	out = captureStdout(t, func() { PrintKV("key", "value") })
	assert.Empty(t, out)

	out = captureStdout(t, func() { PrintKVWithPrefix("svc", "key", "value") })
	assert.Empty(t, out)

	out = captureStdout(t, func() { PrintMap(map[string]any{"alpha": 1}) })
	assert.Empty(t, out)
}

func TestPrettyFunctionsAlwaysPrint(t *testing.T) {
	out := captureStdout(t, func() { PrettyKV("key", "value") })
	assert.Contains(t, out, "key")
	assert.Contains(t, out, "value")

	out = captureStdout(t, func() { PrettyKVWithPrefix("[p]", "key", "value") })
	assert.Contains(t, out, "[p]")
	assert.Contains(t, out, "key")
	assert.Contains(t, out, "value")

	out = captureStdout(t, func() { PrettyMap(map[string]any{"alpha": 1}) })
	assert.Contains(t, out, "alpha")
	assert.Contains(t, out, "1")
}

func TestGetCurrentDirectory(t *testing.T) {
	dir := GetCurrentDirectory()
	assert.NotEmpty(t, dir)
	assert.True(t, filepath.IsAbs(dir))
	assert.False(t, strings.Contains(dir, "\\"))
}
