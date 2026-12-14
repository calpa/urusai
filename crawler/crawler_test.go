package crawler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/calpa/urusai/config"
)

func testConfig() *config.Config {
	cfg := &config.Config{
		RootURLs:        []string{"http://example.com"},
		BlacklistedURLs: []string{},
		UserAgents:      []string{"test-bot"},
		MinSleep:        1,
		MaxSleep:        1,
		MaxDepth:        3,
		Timeout:         60,
		Concurrency:     1,
	}
	cfg.Blacklist = make(map[string]struct{})
	return cfg
}

// newPlainClientCrawler is used for tests of response handling. Tests of the
// production network policy use NewCrawler without replacing the client.
func newPlainClientCrawler(cfg *config.Config) *Crawler {
	c := NewCrawler(cfg)
	c.httpClient = &http.Client{Timeout: 2 * time.Second}
	return c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestCrawlerPacesRepeatedRootFailures(t *testing.T) {
	cfg := testConfig()
	cfg.Timeout = 1
	cfg.MinSleep = 1
	cfg.MaxSleep = 1
	c := NewCrawler(cfg)

	var attempts atomic.Int32
	c.httpClient = &http.Client{
		Timeout: 100 * time.Millisecond,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, errors.New("injected transport failure")
		}),
	}

	c.Crawl(context.Background())
	if got := attempts.Load(); got > 2 {
		t.Fatalf("root failure loop made %d attempts in a one-second crawl, want at most 2", got)
	}
}

func TestRequestBodyCompleteness(t *testing.T) {
	wantBody := strings.Repeat("A", 2048)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, wantBody)
	}))
	defer ts.Close()

	c := newPlainClientCrawler(testConfig())
	got, err := c.request(context.Background(), ts.URL)
	if err != nil {
		t.Fatalf("request(%q) returned error: %v", ts.URL, err)
	}
	if got != wantBody {
		t.Errorf("body truncated: got %d bytes, want %d bytes", len(got), len(wantBody))
	}
}

func TestRequestLargeBodyCapped(t *testing.T) {
	twoMB := strings.Repeat("X", 2*1024*1024)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, twoMB)
	}))
	defer ts.Close()

	c := newPlainClientCrawler(testConfig())
	got, err := c.request(context.Background(), ts.URL)
	if err != nil {
		t.Fatalf("request returned error: %v", err)
	}
	if len(got) != responseBodyLimit {
		t.Errorf("expected exactly %d bytes, got %d bytes", responseBodyLimit, len(got))
	}
}

func TestRequestRejectsErrorStatuses(t *testing.T) {
	tests := []struct {
		status     int
		retryAfter string
		wantRetry  time.Duration
	}{
		{http.StatusTooManyRequests, "2", 2 * time.Second},
		{http.StatusForbidden, "", 0},
		{http.StatusInternalServerError, "", 0},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("status_%d", tt.status), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.WriteHeader(tt.status)
				fmt.Fprint(w, "error-body")
			}))
			defer ts.Close()

			_, err := newPlainClientCrawler(testConfig()).request(context.Background(), ts.URL)
			if err == nil {
				t.Fatalf("status %d unexpectedly accepted", tt.status)
			}
			var statusErr *httpStatusError
			if !errors.As(err, &statusErr) {
				t.Fatalf("error %T is not an httpStatusError", err)
			}
			if statusErr.statusCode != tt.status {
				t.Errorf("statusCode=%d, want %d", statusErr.statusCode, tt.status)
			}
			if statusErr.retryAfter != tt.wantRetry {
				t.Errorf("retryAfter=%v, want %v", statusErr.retryAfter, tt.wantRetry)
			}
		})
	}
}

func TestRequestRejectsNonHTML(t *testing.T) {
	tests := []string{"text/plain", "application/octet-stream"}
	for _, contentType := range tests {
		t.Run("content_type_"+contentType, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if contentType != "" {
					w.Header().Set("Content-Type", contentType)
				}
				fmt.Fprint(w, `<a href="/x">x</a>`)
			}))
			defer ts.Close()

			if _, err := newPlainClientCrawler(testConfig()).request(context.Background(), ts.URL); err == nil {
				t.Fatalf("content type %q unexpectedly accepted", contentType)
			}
		})
	}
}

func TestSecureClientFailsClosedWhenProxyConfigured(t *testing.T) {
	originalProxyFromEnvironment := proxyFromEnvironment
	proxyFromEnvironment = func(req *http.Request) (*url.URL, error) {
		return &url.URL{Scheme: "http", Host: "proxy.example:8080"}, nil
	}
	defer func() { proxyFromEnvironment = originalProxyFromEnvironment }()

	client := newSecureHTTPClient()
	req, err := http.NewRequest("GET", "http://urusai-proxy-test.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := client.Transport.(*http.Transport).Proxy(req)
	if err == nil {
		t.Fatalf("expected proxy failure, got proxy URL %v", proxyURL)
	}
}

func TestSecureClientBlocksLoopback(t *testing.T) {
	victim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "victim")
	}))
	defer victim.Close()

	body, err := NewCrawler(testConfig()).request(context.Background(), victim.URL)
	if err == nil {
		t.Fatalf("loopback request unexpectedly succeeded with body %q", body)
	}
}

func TestDialPublicAddrRejectsNonPublicLiterals(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:80", "0.0.0.0:80", "169.254.169.254:80"} {
		conn, err := dialPublicAddr(context.Background(), "tcp", addr)
		if err == nil {
			conn.Close()
			t.Errorf("dialPublicAddr(%q) unexpectedly succeeded", addr)
		}
	}
}

func TestRedirectPolicyRejectsNonPublicIPLiteral(t *testing.T) {
	client := newSecureHTTPClient()
	req, err := http.NewRequest("GET", "http://0.0.0.0:8080/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRedirect(req, nil); err == nil {
		t.Fatal("redirect to 0.0.0.0 unexpectedly accepted")
	}

	publicReq, err := http.NewRequest("GET", "https://example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.CheckRedirect(publicReq, nil); err != nil {
		t.Fatalf("public redirect unexpectedly rejected: %v", err)
	}
}

func TestNewCrawlerWarnsWhenProxyConfigured(t *testing.T) {
	originalProxyFromEnvironment := proxyFromEnvironment
	proxyFromEnvironment = func(req *http.Request) (*url.URL, error) {
		return url.Parse("http://user:secret@proxy.example:8080")
	}
	defer func() { proxyFromEnvironment = originalProxyFromEnvironment }()

	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)

	NewCrawler(testConfig())
	if !strings.Contains(out.String(), "WARNING: a proxy is configured") {
		t.Fatalf("expected a warning at start-up, got %q", out.String())
	}
	if strings.Contains(out.String(), "secret") {
		t.Fatalf("the warning leaked the credentials of the proxy: %q", out.String())
	}
}

func TestIsValidURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"http://example.com", true},
		{"https://example.com", true},
		{"http://example.com/path", true},
		{"http://example.com:8080", true},
		{"https://[2606:4700:4700::1111]/", true},
		{"ftp://example.com", false},
		{"httpss://example.com", false},
		{"http://user@example.com", false},
		{"example.com", false},
		{"", false},
		{"javascript:alert(1)", false},
	}
	c := newPlainClientCrawler(testConfig())
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			got := c.isValidURL(tt.url)
			if got != tt.want {
				t.Errorf("isValidURL(%q) = %v, want %v", tt.url, got, tt.want)
			}
		})
	}
}

func TestExtractURLs(t *testing.T) {
	c := newPlainClientCrawler(testConfig())

	body := `<a href="http://example.com/page1">link1</a>` +
		`<a href="http://example.com/page2">link2</a>` +
		`<a href="#fragment">fragment</a>` +
		`<a href='http://example.com/page3'>link3</a>`

	urls := c.extractURLs(body, "http://example.com")
	expected := []string{
		"http://example.com/page1",
		"http://example.com/page2",
		"http://example.com/page3",
	}
	if len(urls) != len(expected) {
		t.Fatalf("extractURLs returned %d urls, want %d: %v", len(urls), len(expected), urls)
	}
	for i, exp := range expected {
		if urls[i] != exp {
			t.Errorf("urls[%d] = %q, want %q", i, urls[i], exp)
		}
	}
}

func TestExtractURLsRelativeResolution(t *testing.T) {
	c := newPlainClientCrawler(testConfig())
	body := `<a href="/about">about</a>`
	urls := c.extractURLs(body, "http://example.com")
	if len(urls) != 1 || urls[0] != "http://example.com/about" {
		t.Errorf("relative URL not resolved: got %v", urls)
	}
}

func TestExtractURLsCapsAndDeduplicatesWithoutDNSFiltering(t *testing.T) {
	var body strings.Builder
	for i := 0; i < maxExtractedLinks+100; i++ {
		fmt.Fprintf(&body, `<a href="http://h%03d.invalid/">x</a>`, i)
	}
	body.WriteString(`<a href="http://h000.invalid/">duplicate</a>`)

	start := time.Now()
	urls := newPlainClientCrawler(testConfig()).extractURLs(body.String(), "http://example.com")
	if len(urls) != maxExtractedLinks {
		t.Fatalf("extractURLs returned %d links, want cap %d", len(urls), maxExtractedLinks)
	}
	seen := make(map[string]struct{}, len(urls))
	for _, link := range urls {
		if _, exists := seen[link]; exists {
			t.Fatalf("duplicate link returned: %s", link)
		}
		seen[link] = struct{}{}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("extraction unexpectedly slow; possible network validation: %v", elapsed)
	}
}

func TestIsBlacklisted(t *testing.T) {
	cfg := testConfig()
	cfg.Blacklist = map[string]struct{}{
		"/login": {},
		"/admin": {},
	}
	c := newPlainClientCrawler(cfg)

	tests := []struct {
		url  string
		want bool
	}{
		{"http://example.com/login", true},
		{"http://example.com/admin/page", true},
		{"http://example.com/home", false},
		{"http://other.com/login", true},
	}
	for _, tt := range tests {
		if got := c.isBlacklisted(tt.url); got != tt.want {
			t.Errorf("isBlacklisted(%q) = %v, want %v", tt.url, got, tt.want)
		}
	}
}

func TestTransientBlacklistExactTTLAndCapacity(t *testing.T) {
	b := newTransientBlacklist(3, time.Hour)
	for i := 0; i < 5; i++ {
		b.add(fmt.Sprintf("http://example.com/%d", i))
	}
	if len(b.entries) != 3 {
		t.Fatalf("blacklist size=%d, want bounded size 3", len(b.entries))
	}

	b = newTransientBlacklist(10, time.Hour)
	b.add("http://example.com/dead")
	if !b.contains("http://example.com/dead") {
		t.Fatal("exact transient blacklist entry missing")
	}
	if b.contains("http://example.com/dead/child") {
		t.Fatal("transient blacklist should use exact matching")
	}

	b.mu.Lock()
	b.entries["http://example.com/expired"] = time.Now().Add(-time.Second)
	b.mu.Unlock()
	if b.contains("http://example.com/expired") {
		t.Fatal("expired transient entry still present")
	}
}

func TestConcurrentBrowseUsesWorkerLocalLinks(t *testing.T) {
	cfg := testConfig()
	c := NewCrawler(cfg)
	c.startTime = time.Now()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			links := []string{"http://127.0.0.1:1"}
			c.browseFromLinks(context.Background(), links, 1)
		}()
	}
	wg.Wait()
}

func TestBackoffDuration(t *testing.T) {
	c := newPlainClientCrawler(testConfig())
	if got := c.backoffDuration(1, 0); got != time.Second {
		t.Errorf("first backoff=%v, want 1s", got)
	}
	if got := c.backoffDuration(2, 0); got != 2*time.Second {
		t.Errorf("second backoff=%v, want 2s", got)
	}
	if got := c.backoffDuration(3, 0); got != 4*time.Second {
		t.Errorf("third backoff=%v, want 4s", got)
	}
	if got := c.backoffDuration(100, 0); got > maxBackoff {
		t.Errorf("backoff exceeds cap: %v", got)
	}
	if got := c.backoffDuration(1, maxRetryAfter+time.Minute); got != maxRetryAfter {
		t.Errorf("retry-after backoff=%v, want cap %v", got, maxRetryAfter)
	}
}

func TestParseRetryAfter(t *testing.T) {
	if got := parseRetryAfter("3"); got != 3*time.Second {
		t.Errorf("parseRetryAfter seconds=%v, want 3s", got)
	}
	if got := parseRetryAfter("not-a-value"); got != 0 {
		t.Errorf("parseRetryAfter invalid=%v, want 0", got)
	}
	if got := parseRetryAfter("999999"); got != maxRetryAfter {
		t.Errorf("parseRetryAfter large=%v, want cap %v", got, maxRetryAfter)
	}
	if got := parseRetryAfter("9223372036854775807"); got != maxRetryAfter {
		t.Errorf("parseRetryAfter overflow candidate=%v, want cap %v", got, maxRetryAfter)
	}
}

func TestMergeLinks(t *testing.T) {
	existing := []string{"http://example.com/a"}
	additions := []string{"http://example.com/a", "http://example.com/b", "http://example.com/c"}
	got := mergeLinks(existing, additions, "http://example.com/c", 2)
	want := []string{"http://example.com/a", "http://example.com/b"}
	if len(got) != len(want) {
		t.Fatalf("mergeLinks length=%d, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("mergeLinks[%d]=%q, want %q", i, got[i], want[i])
		}
	}
}
