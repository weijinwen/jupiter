// Copyright 2020 Douyu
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
	"io/ioutil"
	"log"
	"path/filepath"
	"sync"

	"github.com/fsnotify/fsnotify"
	"github.com/weijinwen/jupiter/pkg/util/xfile"
	"github.com/weijinwen/jupiter/pkg/util/xgo"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

// fileDataSource file provider.
type fileDataSource struct {
	path        string
	dir         string
	enableWatch bool
	changed     chan struct{}
	done        chan struct{}
	ready       chan struct{}
	mu          sync.Mutex
	closed      bool
	closeOnce   sync.Once
}

// NewDataSource returns new fileDataSource.
func NewDataSource(path string, watch bool) *fileDataSource {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		xlog.Jupiter().Panic("new datasource", xlog.Any("err", err))
	}

	dir := xfile.CheckAndGetParentDir(absolutePath)
	ds := &fileDataSource{path: absolutePath, dir: dir, enableWatch: watch}
	if watch {
		ds.changed = make(chan struct{}, 1)
		ds.done = make(chan struct{})
		ds.ready = make(chan struct{})
		xgo.Go(ds.watch)
		<-ds.ready
	}
	return ds
}

// ReadConfig ...
func (fp *fileDataSource) ReadConfig() (content []byte, err error) {
	return ioutil.ReadFile(fp.path)
}

// Close ...
func (fp *fileDataSource) Close() error {
	fp.closeOnce.Do(func() {
		fp.mu.Lock()
		fp.closed = true
		if fp.done != nil {
			close(fp.done)
		}
		if fp.changed != nil {
			close(fp.changed)
		}
		fp.mu.Unlock()
	})
	return nil
}

// IsConfigChanged ...
func (fp *fileDataSource) IsConfigChanged() <-chan struct{} {
	return fp.changed
}

// Watch file and automate update.
func (fp *fileDataSource) watch() {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		xlog.Jupiter().Fatal("new file watcher", xlog.FieldMod("file datasource"), xlog.Any("err", err))
	}

	defer w.Close()
	if err = w.Add(fp.dir); err != nil {
		log.Fatal(err)
	}
	close(fp.ready)
	for {
		select {
		case <-fp.done:
			return
		case event, ok := <-w.Events:
			if !ok {
				return
			}
			xlog.Jupiter().Debug("read watch event",
				xlog.FieldMod("file datasource"),
				xlog.String("event", filepath.Clean(event.Name)),
				xlog.String("path", filepath.Clean(fp.path)),
			)
			// we only care about the config file with the following cases:
			// 1 - if the config file was modified or created
			// 2 - if the config file was renamed/removed (atomic replace)
			const changedMask = fsnotify.Write | fsnotify.Create | fsnotify.Rename | fsnotify.Remove
			if event.Op&changedMask != 0 && filepath.Clean(event.Name) == filepath.Clean(fp.path) {
				log.Println("modified file: ", event.Name)
				fp.mu.Lock()
				if !fp.closed {
					select {
					case fp.changed <- struct{}{}:
					default:
					}
				}
				fp.mu.Unlock()
			}
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			xlog.Jupiter().Error("read watch error", xlog.FieldMod("file datasource"), xlog.Any("err", err))
		}
	}
}
