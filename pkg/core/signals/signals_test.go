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

//go:build !windows

package signals

import (
	"os"
	"syscall"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"
)

func TestShutdownSIGQUIT(t *testing.T) {
	quit := make(chan bool, 1)
	Convey("test shutdown signal by SIGQUIT", t, func(c C) {
		Shutdown(func(grace bool) { quit <- grace })
		process, err := os.FindProcess(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if err := process.Signal(syscall.SIGQUIT); err != nil {
			t.Fatal(err)
		}
		select {
		case grace := <-quit:
			c.So(grace, ShouldEqual, false)
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown callback did not receive SIGQUIT")
		}
	})
}
