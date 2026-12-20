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

package governor

import (
	"encoding/json"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"

	"github.com/weijinwen/jupiter/pkg/worker"
)

var (
	// DefaultServeMux ...
	DefaultServeMux = http.NewServeMux()
	routesMu        sync.RWMutex
	routes          = []string{}
)

func init() {
	// 获取全部治理路由
	HandleFunc("/routes", func(resp http.ResponseWriter, req *http.Request) {
		resp.Header().Set("Content-Type", "application/json; charset=utf-8")
		routesMu.RLock()
		snapshot := slices.Clone(routes)
		routesMu.RUnlock()
		_ = json.NewEncoder(resp).Encode(snapshot)
	})

	registerProfilingRoutes()
	worker.RegisterGovernorHandlers(HandleFunc)

	if info, ok := debug.ReadBuildInfo(); ok {
		HandleFunc("/modInfo", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			encoder := json.NewEncoder(w)
			if r.URL.Query().Get("pretty") == "true" {
				encoder.SetIndent("", "    ")
			}
			_ = encoder.Encode(info)
		})
	}
}

// HandleFunc ...
func HandleFunc(pattern string, handler http.HandlerFunc) {
	DefaultServeMux.HandleFunc(pattern, handler)
	routesMu.Lock()
	routes = append(routes, pattern)
	routesMu.Unlock()
}
