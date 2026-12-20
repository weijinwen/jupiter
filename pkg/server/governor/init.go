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
	"os"
	"strings"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/weijinwen/jupiter/pkg"
	"github.com/weijinwen/jupiter/pkg/conf"
	"github.com/weijinwen/jupiter/pkg/util/xstring"
	"github.com/weijinwen/jupiter/pkg/xlog"
)

func init() {
	conf.OnLoaded(func(c *conf.Configuration) {
		xlog.Jupiter().Info("hook config, init runtime(governor)")
	})

	registerHandlers()
}

func registerHandlers() {
	HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("SUCCESS"))
	})

	HandleFunc("/configs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		encoder := json.NewEncoder(w)
		if r.URL.Query().Get("pretty") == "true" {
			encoder.SetIndent("", "    ")
		}
		_ = encoder.Encode(sanitizeConfigMap(conf.Traverse(".")))
	})

	HandleFunc("/debug/config", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(200)
		_, _ = w.Write(xstring.PrettyJSONBytes(sanitizeConfigMap(conf.Traverse("."))))
	})

	HandleFunc("/debug/env", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(200)
		_ = json.NewEncoder(w).Encode(sanitizeEnviron(os.Environ()))
	})

	HandleFunc("/build/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		serverStats := map[string]string{
			"name":           pkg.Name(),
			"appID":          pkg.AppID(),
			"appMode":        pkg.AppMode(),
			"appVersion":     pkg.AppVersion(),
			"jupiterVersion": pkg.JupiterVersion(),
			"buildUser":      pkg.BuildUser(),
			"buildHost":      pkg.BuildHost(),
			"buildTime":      pkg.BuildTime(),
			"startTime":      pkg.StartTime(),
			"hostName":       pkg.HostName(),
			"goVersion":      pkg.GoVersion(),
		}
		_ = json.NewEncoder(w).Encode(serverStats)
	})

	HandleFunc("/debug/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		encoder := json.NewEncoder(w)
		if r.URL.Query().Get("pretty") == "true" {
			encoder.SetIndent("", "    ")
		}
		_ = encoder.Encode(collectStatsCachedContext(r.Context()))
	})

	HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		promhttp.Handler().ServeHTTP(w, r)
	})
}

var sensitiveConfigKeySubstrings = []string{
	"password", "passwd", "secret", "token", "apikey", "api_key",
	"privatekey", "private_key", "accesskey", "access_key",
	"credential", "authorization", "dsn",
}

var sensitiveEnvKeySubstrings = []string{
	"password", "passwd", "secret", "token", "key",
	"credential", "dsn", "auth", "cookie", "private",
}

func isSensitiveConfigKey(key string) bool {
	lower := strings.ToLower(key)
	for _, sub := range sensitiveConfigKeySubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func isSensitiveEnvKey(key string) bool {
	lower := strings.ToLower(key)
	for _, sub := range sensitiveEnvKeySubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func sanitizeConfigMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		if isSensitiveConfigKey(k) {
			if s, ok := v.(string); ok {
				if s == "" {
					out[k] = ""
				} else {
					out[k] = "***"
				}
				continue
			}
			if v != nil {
				out[k] = "***"
				continue
			}
			out[k] = nil
			continue
		}
		out[k] = sanitizeConfigValue(v)
	}
	return out
}

func sanitizeConfigValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return sanitizeConfigMap(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = sanitizeConfigValue(item)
		}
		return out
	default:
		return v
	}
}

func sanitizeEnviron(env []string) []string {
	out := make([]string, len(env))
	for i, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if ok && val != "" && isSensitiveEnvKey(key) {
			out[i] = key + "=***"
			continue
		}
		out[i] = entry
	}
	return out
}
