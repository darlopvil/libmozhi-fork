package libmozhi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A 429 skips that model until its limit frees up, so the next one of the
// list takes over; the error says which limit and never the organization.
func TestGroqRateLimitRotation(t *testing.T) {
	used := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.Write([]byte(`{"data":[{"id":"m20","active":true},{"id":"m120","active":true}]}`))
			return
		}
		body := make([]byte, r.ContentLength)
		r.Body.Read(body)
		model := "m120"
		if strings.Contains(string(body), `"model":"m20"`) {
			model = "m20"
		}
		used[model]++
		if model == "m20" {
			w.Header().Set("retry-after", "864")
			w.WriteHeader(429)
			w.Write([]byte(`{"error":{"message":"Rate limit reached for model ` + "`m20`" + ` in organization ` + "`org_01abcdefghijklmnop`" +
				` service tier ` + "`on_demand`" + ` on requests per day (RPD): Limit 100, Used 100, Requested 1. Please try again in 14m24s.","type":"requests","code":"rate_limit_exceeded"}}`))
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"hola"}}]}`))
	}))
	defer srv.Close()
	groqCatalog.active, groqCatalog.gone, groqCatalog.why = nil, nil, nil
	defer func() { groqCatalog.active, groqCatalog.gone, groqCatalog.why = nil, nil, nil }()

	got, err := groqChat(srv.URL, "key", "m20,m120", "system", "hello", 0.3)
	if err != nil || got != "hola" {
		t.Fatalf("got %q, %v", got, err)
	}
	if used["m20"] != 1 || used["m120"] != 1 {
		t.Errorf("m20 should be tried once and then skipped: %v", used)
	}
	// m20 stays skipped: the next request goes straight to m120.
	if got, _ := groqChat(srv.URL, "key", "m20,m120", "system", "hello", 0.3); got != "hola" || used["m20"] != 1 {
		t.Errorf("m20 not skipped: %v", used)
	}
	// Both out: the error says why for each, without the organization.
	groqSkip("m120", time.Now().Add(time.Hour), "requests-per-day limit")
	_, err = groqChat(srv.URL, "key", "m20,m120", "system", "hello", 0.3)
	if err == nil || !strings.Contains(err.Error(), "m20: requests-per-day limit, until ") ||
		!strings.Contains(err.Error(), "m120: requests-per-day limit, until ") || strings.Contains(err.Error(), "org_") {
		t.Errorf("all skipped: %v", err)
	}
}

func TestGroqLimitInfo(t *testing.T) {
	for _, c := range []struct {
		header, msg, kind string
		wait              time.Duration
	}{
		{"", "... on requests per minute (RPM): Limit 10, Used 10, Requested 1. Please try again in 5.5s.", "requests-per-minute limit", 6 * time.Second},
		{"", "... on requests per day (RPD): Limit 100, Used 100, Requested 1. Please try again in 2h3m4s.", "requests-per-day limit", 2*time.Hour + 3*time.Minute + 4*time.Second},
		{"30", "... on tokens per minute (TPM): Limit 8000 ...", "tokens-per-minute limit", 30 * time.Second},
		{"", "something else", "rate limit", time.Minute},
	} {
		res := &http.Response{Header: http.Header{}}
		if c.header != "" {
			res.Header.Set("retry-after", c.header)
		}
		kind, wait := groqLimitInfo(res, []byte(`{"error":{"message":"`+c.msg+`"}}`))
		if kind != c.kind || wait != c.wait {
			t.Errorf("%q: got %s %s, want %s %s", c.msg, kind, wait, c.kind, c.wait)
		}
	}
}

func TestHealthScrubOrg(t *testing.T) {
	if got := healthScrub("limit in organization `org_01abcdefghijklmnop` reached"); strings.Contains(got, "01abcdefghijklmnop") {
		t.Errorf("organization id kept: %s", got)
	}
}
