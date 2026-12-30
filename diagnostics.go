package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// This source is separate from the public, embedded assets.
//
//go:embed main.go
var serverSource string

var (
	dsnPattern    = regexp.MustCompile(`^https://([a-f0-9]{32})@(errors\.m\.[a-z0-9.-]{3,244})/([1-9][0-9]{0,9})$`)
	commitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	quoted        = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)
	domainLabel   = regexp.MustCompile("^([a-z0-9]|[a-z0-9][a-z0-9-]{0,61}[a-z0-9])$")
	domainSuffix  = regexp.MustCompile("^[a-z]{2,63}$")
	sharedRange   = netip.MustParsePrefix("100.64.0.0/10")
)

type diagnostics struct {
	client                       *http.Client
	endpoint, host, key, release string
	mu                           sync.Mutex
	reset, retry                 time.Time
	remaining, pending           int
}

func validGateway(host string) bool {
	labels := strings.Split(host, ".")
	if len(labels) < 4 || !domainSuffix.MatchString(labels[len(labels)-1]) {
		return false
	}
	for _, label := range labels {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func productionReporter() *diagnostics {
	if os.Getenv("COOLIFY_BRANCH") != "main" || os.Getenv("COOLIFY_ENVIRONMENT_NAME") != "production" ||
		!slices.Contains(strings.Split(os.Getenv("COOLIFY_FQDN"), ","), "htp.kastro.is") {
		return nil
	}
	release := os.Getenv("SOURCE_COMMIT")
	// Dial the pinned NetBird address while authenticating the DSN hostname.
	host, address, ok := strings.Cut(os.Getenv("BUGSINK_NETBIRD_TARGET"), "@")
	ip, err := netip.ParseAddr(address)
	parts := dsnPattern.FindStringSubmatch(os.Getenv("BUGSINK_DSN"))
	if !ok || err != nil || !sharedRange.Contains(ip) || parts == nil ||
		parts[2] != host || !validGateway(host) || !commitPattern.MatchString(release) {
		return nil
	}
	return &diagnostics{
		host: parts[2], key: parts[1], release: release, endpoint: "https://" + ip.String() + "/api/" + parts[3] + "/envelope/",
		client: &http.Client{
			Timeout:       1200 * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{ServerName: parts[2], MinVersion: tls.VersionTLS12}},
		},
	}
}

// Preserve net/http's panic and cancellation behavior. Only fixed labels for
// the two registered patterns are available here. Never read a request URL.
func (d *diagnostics) observe(next http.Handler) http.Handler {
	if d == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				if p != http.ErrAbortHandler {
					label := "<other>"
					if r.Pattern == "/" || r.Pattern == "/healthz" {
						label = r.Pattern
					}
					d.report(p, label)
				}
				panic(p)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type deliveryCheck struct{}

// A panic value can contain a request or an object whose String method has
// side effects. Keep known runtime diagnostics without interpolating values.
func panicMessage(p any) string {
	switch v := p.(type) {
	case deliveryCheck:
		return "Synthetic diagnostic check"
	case runtime.Error:
		for _, kind := range []string{"invalid memory address or nil pointer dereference", "index out of range", "slice bounds out of range", "integer divide by zero", "assignment to entry in nil map", "invalid memory address", "invalid slice length", "hash of unhashable type"} {
			if strings.HasPrefix(v.Error(), "runtime error: "+kind) {
				return "runtime error: " + kind
			}
		}
		return "Go runtime panic"
	}
	return "Unhandled HTTP server panic"
}

type frame struct {
	File     string `json:"filename"`
	Line     int    `json:"lineno"`
	InApp    bool   `json:"in_app"`
	Function string `json:"function,omitempty"`
	Code     string `json:"context_line,omitempty"`
}

func serverFrames() []frame {
	var pc [48]uintptr
	it := runtime.CallersFrames(pc[:runtime.Callers(2, pc[:])])
	lines := strings.Split(serverSource, "\n")
	var out []frame
	// Skip this reporter and its deferred recovery handler.
	atPanic := false
	for {
		f, more := it.Next()
		if f.Function == "runtime.gopanic" {
			atPanic = true
		}
		pkg, symbol, _ := strings.Cut(f.Function, ".")
		if atPanic && (pkg == "main" || pkg == "hacktheplanet") && filepath.Base(f.File) == "main.go" && f.Line > 0 && f.Line <= len(lines) {
			function, _, _ := strings.Cut(symbol, ".")
			code := strings.TrimSpace(lines[f.Line-1])
			if len(code) > 200 || strings.ContainsAny(code, "`") || strings.Contains(code, "//") || strings.Contains(code, "os.Getenv") {
				code = "[omitted]"
			} else {
				code = quoted.ReplaceAllString(code, `"…"`)
			}
			out = append(out, frame{"main.go", f.Line, true, function, code})
		}
		if !more || len(out) == 8 {
			break
		}
	}
	slices.Reverse(out)
	return out
}

func (d *diagnostics) begin() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if now.Before(d.retry) || d.pending >= 2 {
		return false
	}
	if !now.Before(d.reset) {
		d.remaining = 20
		d.reset = now.Add(time.Minute)
	}
	if d.remaining == 0 {
		return false
	}
	d.remaining--
	d.pending++
	return true
}

func (d *diagnostics) report(p any, route string) (sent bool) {
	if !d.begin() {
		return false
	}
	status := 0
	defer func() {
		// Reporting cannot supersede the original panic.
		_ = recover()
		d.mu.Lock()
		defer d.mu.Unlock()
		d.pending--
		if status == http.StatusTooManyRequests {
			d.retry = time.Now().Add(time.Minute)
		} else if !sent {
			d.retry = time.Now().Add(5 * time.Second)
		}
	}()
	var rawID [16]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return false
	}
	id := hex.EncodeToString(rawID[:])
	frames := serverFrames()
	site := "unmapped"
	exception := map[string]any{"type": "Panic", "value": panicMessage(p)}
	if len(frames) > 0 {
		site = fmt.Sprintf("main.go:%d", frames[len(frames)-1].Line)
		exception["stacktrace"] = map[string]any{"frames": frames}
	}
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	if enc.Encode(map[string]string{"event_id": id}) != nil || enc.Encode(map[string]string{"type": "event"}) != nil ||
		enc.Encode(map[string]any{
			"event_id": id, "platform": "go", "level": "error", "environment": "production", "release": d.release,
			"transaction": route, "timestamp": time.Now().UTC(), "fingerprint": []string{"server-v2", "server", route, "Panic", site},
			"exception": map[string]any{"values": []any{exception}},
		}) != nil || body.Len() > 32768 {
		return false
	}
	req, err := http.NewRequest(http.MethodPost, d.endpoint, &body)
	if err != nil {
		return false
	}
	req.Host = d.host
	req.Header.Set("Content-Type", "application/x-sentry-envelope")
	req.Header.Set("X-Sentry-Auth", "Sentry sentry_version=7, sentry_key="+d.key)
	res, err := d.client.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	status = res.StatusCode
	return status >= 200 && status < 300
}
