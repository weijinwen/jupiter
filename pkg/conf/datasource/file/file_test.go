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
	_, ok := <-ds.IsConfigChanged()
	assert.False(t, ok)
	assert.NoError(t, ds.Close())
}
