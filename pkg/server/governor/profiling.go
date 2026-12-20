package governor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"strconv"
	"strings"
	"time"

	"github.com/google/pprof/profile"
)

const (
	profilingPath          = "/debug/pprof/"
	maxProfileSeconds      = 300
	maxSymbolBodyBytes     = 1 << 20
	maxSymbolResponseBytes = 4 << 20
)

// Use the runtime APIs directly so profiling is registered only on the governor mux.
func registerProfilingRoutes() {
	HandleFunc(profilingPath, serveRuntimeProfile)
	HandleFunc(profilingPath+"cmdline", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, strings.Join(os.Args, "\x00"))
	})
	HandleFunc(profilingPath+"profile", func(w http.ResponseWriter, r *http.Request) {
		seconds, _ := strconv.ParseInt(r.FormValue("seconds"), 10, 64)
		duration := profileDuration(float64(seconds), 30*time.Second)
		serveTimedProfile(w, r, "profile", duration, pprof.StartCPUProfile, pprof.StopCPUProfile)
	})
	HandleFunc(profilingPath+"symbol", serveProfileSymbols)
	HandleFunc(profilingPath+"trace", func(w http.ResponseWriter, r *http.Request) {
		seconds, _ := strconv.ParseFloat(r.FormValue("seconds"), 64)
		duration := profileDuration(seconds, time.Second)
		serveTimedProfile(w, r, "trace", duration, trace.Start, trace.Stop)
	})
}

var profileIndex = template.Must(template.New("pprof").Parse(`<!doctype html>
<html><head><title>/debug/pprof/</title></head><body>
<h1>/debug/pprof/</h1>
<p>Set debug=1 to download profiles in text format.</p>
<ul>
{{range .}}<li><a href="{{.Name}}?debug=1">{{.Name}}</a> ({{.Count}})</li>{{end}}
<li><a href="cmdline">Command line</a></li>
<li><a href="profile">CPU profile</a></li>
<li><a href="symbol">Program symbols</a></li>
<li><a href="trace">Execution trace</a></li>
</ul>
<a href="goroutine?debug=2">Full goroutine stack dump</a>
</body></html>`))

func serveRuntimeProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	name := strings.TrimPrefix(r.URL.Path, profilingPath)
	if name == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = profileIndex.Execute(w, pprof.Profiles())
		return
	}

	p := pprof.Lookup(name)
	if p == nil {
		writeProfileError(w, http.StatusNotFound, "Unknown profile")
		return
	}

	debug, _ := strconv.Atoi(r.FormValue("debug"))
	if seconds := r.FormValue("seconds"); seconds != "" {
		serveProfileDelta(w, r, p, seconds, debug)
		return
	}

	if gc, _ := strconv.Atoi(r.FormValue("gc")); name == "heap" && gc > 0 {
		runtime.GC()
	}
	if debug == 0 {
		profileAttachment(w, name)
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	_ = p.WriteTo(w, debug)
}

func profileDuration(seconds float64, fallback time.Duration) time.Duration {
	if seconds <= 0 {
		return fallback
	}
	if seconds > float64(maxProfileSeconds) {
		return time.Duration(maxProfileSeconds) * time.Second
	}
	return time.Duration(seconds * float64(time.Second))
}

func serveTimedProfile(w http.ResponseWriter, r *http.Request, name string, duration time.Duration, start func(io.Writer) error, stop func()) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	profileDeadline(w, r, duration)
	profileAttachment(w, name)
	if err := start(w); err != nil {
		writeProfileError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer stop()
	waitForProfile(r, duration)
}

func serveProfileSymbols(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")

	var input io.Reader = strings.NewReader(r.URL.RawQuery)
	if r.Method == http.MethodPost {
		input = io.LimitReader(r.Body, maxSymbolBodyBytes)
	}

	// Read the request before transmitting the response to support HTTP/1 connections.
	var result strings.Builder
	result.WriteString("num_symbols: 1\n")
	reader := bufio.NewReader(input)
	for {
		if result.Len() >= maxSymbolResponseBytes {
			break
		}
		word, readErr := reader.ReadSlice('+')
		pc, parseErr := strconv.ParseUint(strings.TrimSuffix(string(word), "+"), 0, 64)
		if parseErr == nil && pc != 0 {
			if f := runtime.FuncForPC(uintptr(pc)); f != nil {
				_, _ = fmt.Fprintf(&result, "%#x %s\n", pc, f.Name())
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				_, _ = fmt.Fprintf(&result, "reading request: %v\n", readErr)
			}
			break
		}
	}
	_, _ = io.WriteString(w, result.String())
}

func serveProfileDelta(w http.ResponseWriter, r *http.Request, p *pprof.Profile, seconds string, debug int) {
	sec, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil || sec <= 0 || sec > int64(maxProfileSeconds) {
		writeProfileError(w, http.StatusBadRequest, "seconds must be a positive integer")
		return
	}
	duration := time.Duration(sec) * time.Second
	switch p.Name() {
	case "allocs", "block", "goroutine", "goroutineleak", "heap", "mutex", "threadcreate":
	default:
		writeProfileError(w, http.StatusBadRequest, "seconds is unsupported for this profile")
		return
	}
	if debug != 0 {
		writeProfileError(w, http.StatusBadRequest, "seconds and debug are incompatible")
		return
	}

	profileDeadline(w, r, duration)
	before, err := captureProfile(p)
	if err != nil {
		writeProfileError(w, http.StatusInternalServerError, "Could not collect profile")
		return
	}
	if !waitForProfile(r, duration) {
		if err := r.Context().Err(); err == context.DeadlineExceeded {
			writeProfileError(w, http.StatusRequestTimeout, err.Error())
		} else {
			writeProfileError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	after, err := captureProfile(p)
	if err != nil {
		writeProfileError(w, http.StatusInternalServerError, "Could not collect profile")
		return
	}
	before.Scale(-1)
	delta, err := profile.Merge([]*profile.Profile{before, after})
	if err != nil {
		writeProfileError(w, http.StatusInternalServerError, "Could not compute profile delta")
		return
	}
	delta.TimeNanos = after.TimeNanos
	delta.DurationNanos = after.TimeNanos - before.TimeNanos
	profileAttachment(w, p.Name()+"-delta")
	_ = delta.Write(w)
}

func captureProfile(p *pprof.Profile) (*profile.Profile, error) {
	var buf bytes.Buffer
	if err := p.WriteTo(&buf, 0); err != nil {
		return nil, err
	}
	sampledAt := time.Now().UnixNano()
	result, err := profile.Parse(&buf)
	if err != nil {
		return nil, err
	}
	result.TimeNanos = sampledAt
	return result, nil
}

func waitForProfile(r *http.Request, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

func profileDeadline(w http.ResponseWriter, r *http.Request, duration time.Duration) {
	server, _ := r.Context().Value(http.ServerContextKey).(*http.Server)
	if server != nil && server.WriteTimeout > 0 {
		deadline := time.Now().Add(duration).Add(server.WriteTimeout)
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	}
}

func profileAttachment(w http.ResponseWriter, name string) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
}

func writeProfileError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("X-Go-Pprof", "1")
	w.Header().Del("Content-Disposition")
	http.Error(w, message, status)
}
