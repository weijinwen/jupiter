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

package http

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestYaseeDataSource_CloseWithoutWatch(t *testing.T) {
	ds := NewDataSource("http://127.0.0.1:1/config", false)
	assert.Nil(t, ds.IsConfigChanged())
	assert.NoError(t, ds.Close())
	assert.NoError(t, ds.Close())
}

func TestYaseeDataSource_CloseWithWatch(t *testing.T) {
	ds := NewDataSource("http://127.0.0.1:1/config", true)
	require.NotNil(t, ds.IsConfigChanged())
	assert.NoError(t, ds.Close())
	_, ok := <-ds.IsConfigChanged()
	assert.False(t, ok)
	assert.NoError(t, ds.Close())
}

func TestYaseeDataSource_GetConfigInnerFallsBackToCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	t.Chdir(tmp)
	require.NoError(t, os.MkdirAll("configCacheDir", 0755))
	require.NoError(t, os.WriteFile(filepath.Join("configCacheDir", "a-b-c-d"), []byte("cached"), 0644))

	ds := NewDataSource(srv.URL, false)
	content, err := ds.getConfigInner(srv.URL+"?name=a&env=b&target=c&port=d", false)
	require.NoError(t, err)
	assert.Equal(t, "cached", content)
}
