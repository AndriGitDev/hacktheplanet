package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func configured(t *testing.T) *diagnostics {
	t.Helper()
	t.Setenv("COOLIFY_BRANCH", "main")
	t.Setenv("COOLIFY_ENVIRONMENT_NAME", "production")
	t.Setenv("COOLIFY_FQDN", "htp.kastro.is")
	t.Setenv("BUGSINK_NETBIRD_TARGET", "errors.m.example.test@100.100.10.11")
	t.Setenv("SOURCE_COMMIT", strings.Repeat("b", 40))
	t.Setenv("BUGSINK_DSN", "https://"+strings.Repeat("a", 32)+"@errors.m.example.test/42")
	d := productionReporter()
	if d == nil {
		t.Fatal("valid diagnostic configuration refused")
	}
	return d
}
func TestReportingIsolation(t *testing.T) {
	for k, v := range map[string]string{
		"COOLIFY_BRANCH": "pr-1", "COOLIFY_ENVIRONMENT_NAME": "preview", "COOLIFY_FQDN": "preview.example",
		"BUGSINK_NETBIRD_TARGET": "errors.m.example.test@192.0.2.1", "BUGSINK_DSN": "disabled", "SOURCE_COMMIT": "unknown",
	} {
		configured(t)
		t.Setenv(k, v)
		if productionReporter() != nil {
			t.Errorf("%s must disable delivery", k)
		}
	}
}
func TestRejectMismatchedOrMalformedTarget(t *testing.T) {
	for _, target := range []string{
		"", "disabled", "100.100.10.11", "errors.m.other.test@100.100.10.11",
		"errors.m.example.test@100.63.99.99", "errors.m.example.test@100.128.0.0",
		"errors.m.example.test@100.100.10.11@else", "errors.m.example.test@127.0.0.1",
		"errors.m.example.test@100.100.10.11.example", "errors.m.example.test@::ffff:100.100.10.11",
	} {
		configured(t)
		t.Setenv("BUGSINK_NETBIRD_TARGET", target)
		if productionReporter() != nil {
			t.Errorf("unexpected target %q accepted", target)
		}
	}
	for _, host := range []string{"tracker.example.ts.net", "errors.m.-bad.test", "errors.m.example", "errors.m.a..test", "errors.m.example.test."} {
		configured(t)
		t.Setenv("BUGSINK_NETBIRD_TARGET", host+"@100.100.10.11")
		t.Setenv("BUGSINK_DSN", "https://"+strings.Repeat("a", 32)+"@"+host+"/42")
		if productionReporter() != nil {
			t.Errorf("unexpected gateway %q accepted", host)
		}
	}
}

func TestLocalDeliveryCheck(t *testing.T) {
	d := configured(t)
	tr := d.client.Transport.(*http.Transport)
	if tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.ServerName != "errors.m.example.test" || tr.Proxy != nil || d.client.Timeout > 2*time.Second || d.client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("private transport guard changed")
	}
	count := 0
	d.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		count++
		if r.Method != "POST" || r.URL.String() != "https://100.100.10.11/api/42/envelope/" || r.Host != "errors.m.example.test" || r.Header.Get("Content-Type") != "application/x-sentry-envelope" || r.Header.Get("X-Sentry-Auth") == "" {
			t.Fatal("unexpected envelope target")
		}
		data, _ := io.ReadAll(r.Body)
		if strings.Contains(string(data), strings.Repeat("a", 32)) || strings.Contains(string(data), "/home/") {
			t.Fatal("credential or path in event")
		}
		var event struct {
			Transaction string
			Platform    string
			Fingerprint []string
			Exception   struct {
				Values []struct {
					Value      string
					Stacktrace struct{ Frames []frame }
				}
			}
		}
		if err := json.Unmarshal([]byte(strings.Split(string(data), "\n")[2]), &event); err != nil {
			t.Fatal(err)
		}
		if event.Transaction != "<delivery check>" || event.Platform != "go" || len(event.Fingerprint) != 5 || !strings.HasPrefix(event.Fingerprint[4], "main.go:") {
			t.Fatalf("incorrect grouping %+v", event.Fingerprint)
		}
		value := event.Exception.Values[0]
		frames := value.Stacktrace.Frames
		if len(frames) == 0 || value.Value != "Synthetic diagnostic check" {
			t.Fatal("missing panic information")
		}
		site := frames[len(frames)-1]
		if site.File != "main.go" || site.Line < 1 || site.Function != "checkReporting" || !strings.Contains(site.Code, "panic(deliveryCheck") {
			t.Fatalf("missing source location %+v", site)
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	if !checkReporting(d) || count != 1 {
		t.Fatal("expected one check")
	}
}
func TestObservePreservesPanicAndFiltersInput(t *testing.T) {
	d := configured(t)
	sent := 0
	d.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent++
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "private-canary") || !strings.Contains(string(body), "Unhandled HTTP server panic") {
			t.Fatal("unsafe panic value or request in envelope")
		}
		return &http.Response{StatusCode: 429, Body: http.NoBody}, nil
	})
	for _, p := range []any{http.ErrAbortHandler, "private-canary", "private-canary"} {
		func() {
			defer func() {
				if recover() != p {
					t.Fatal("original panic changed")
				}
			}()
			req := httptest.NewRequest("GET", "/private-canary?private-canary", nil)
			req.Header.Set("Authorization", "private-canary")
			d.observe(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(p) })).ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	if sent != 1 || d.pending != 0 {
		t.Fatal("aborts or rate limits mishandled")
	}
}
func TestReporterBounds(t *testing.T) {
	d := configured(t)
	if !d.begin() || !d.begin() || d.begin() {
		t.Fatal("unbounded concurrency")
	}
	d.pending = 0
	for i := 0; i < 18; i++ {
		if !d.begin() {
			t.Fatal("early rate limit")
		}
		d.pending--
	}
	if d.begin() {
		t.Fatal("unbounded rate")
	}
}
