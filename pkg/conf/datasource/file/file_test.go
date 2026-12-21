// Copyright 2026 Douyu
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package file

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileDataSource_CloseWithoutWatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[a]\nb = 1\n"), 0644))

	ds := NewDataSource(path, false)
	assert.Nil(t, ds.IsConfigChanged())
	assert.NoError(t, ds.Close())
	assert.NoError(t, ds.Close())
}

func TestFileDataSource_WatchAndClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[a]\nb = 1\n"), 0644))

	ds := NewDataSource(path, true)
	require.NotNil(t, ds.IsConfigChanged())

	require.NoError(t, os.WriteFile(path, []byte("[a]\nb = 2\n"), 0644))
	select {
	case <-ds.IsConfigChanged():
	case <-time.After(2 * time.Second):
		t.Fatal("config change not detected after write")
	}

	assert.NoError(t, ds.Close())
	for range ds.IsConfigChanged() {
		// An additional event may already be buffered when Close returns.
	}
	assert.NoError(t, ds.Close())
}

func TestNewDataSourceAndReadConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	content := "name = \"jupiter\"\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	ds := NewDataSource(path, false)
	require.NotNil(t, ds)
	assert.Equal(t, dir, ds.dir)
	assert.False(t, ds.enableWatch)
	assert.Nil(t, ds.IsConfigChanged())

	got, err := ds.ReadConfig()
	require.NoError(t, err)
	assert.Equal(t, content, string(got))
}

func TestReadConfigMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.toml")
	ds := NewDataSource(path, false)

	got, err := ds.ReadConfig()
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Nil(t, got)

	watch := NewDataSource(path, true)
	t.Cleanup(func() { assert.NoError(t, watch.Close()) })
	require.NoError(t, os.WriteFile(path, []byte("a = 1"), 0o644))
	select {
	case <-watch.IsConfigChanged():
	case <-time.After(2 * time.Second):
		t.Fatal("config change not detected after file creation")
	}
}

func TestNewDataSourceResolvesRelativePath(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("a = 1"), 0o644))
	t.Chdir(dir)

	ds := NewDataSource("config.toml", false)
	assert.True(t, filepath.IsAbs(ds.path))
	assert.Equal(t, dir, ds.dir)

	got, err := ds.ReadConfig()
	require.NoError(t, err)
	assert.Equal(t, "a = 1", string(got))
}

func TestWatchTriggersChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("a = 1"), 0o644))

	ds := NewDataSource(path, true)
	require.NotNil(t, ds.IsConfigChanged())
	require.NoError(t, os.WriteFile(path, []byte("a = 2"), 0o644))

	select {
	case <-ds.IsConfigChanged():
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for config change event")
	}

	got, err := ds.ReadConfig()
	require.NoError(t, err)
	assert.Equal(t, "a = 2", string(got))

	require.NoError(t, ds.Close())
	for range ds.IsConfigChanged() {
		// An additional event may already be buffered when Close returns.
	}
}

func TestWatchIgnoresOtherFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("a = 1"), 0o644))

	ds := NewDataSource(path, true)
	defer ds.Close()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("ignore"), 0o644))
	select {
	case <-ds.IsConfigChanged():
		t.Fatal("unexpected change event for unrelated file")
	case <-time.After(300 * time.Millisecond):
	}
}
