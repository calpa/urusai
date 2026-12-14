package crawler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/calpa/urusai/config"
	"github.com/calpa/urusai/internal/netpolicy"
)

const (
	maxRedirects             = 5
	responseBodyLimit        = 1 * 1024 * 1024
	maxExtractedLinks        = 200
	maxQueuedLinks           = 500
	maxBackoff               = 10 * time.Minute
	maxRetryAfter            = 15 * time.Minute
	transientBlacklistTTL    = 30 * time.Minute
	transientBlacklistMaxLen = 1024
)

var (
	hrefRegex            = regexp.MustCompile(`href=["'](.*?)["']`)
	proxyFromEnvironment = http.ProxyFromEnvironment
)

// Crawler represents a web crawler that generates random HTTP traffic.
type Crawler struct {
	config             *config.Config
	startTime          time.Time
	httpClient         *http.Client
	transientBlacklist *transientBlacklist
}

// NewCrawler creates a new crawler with the given configuration.
func NewCrawler(cfg *config.Config) *Crawler {
	warnIfProxyConfigured()
	return &Crawler{
		config:             cfg,
		httpClient:         newSecureHTTPClient(),
		transientBlacklist: newTransientBlacklist(transientBlacklistMaxLen, transientBlacklistTTL),
	}
}

// warnIfProxyConfigured states once, at start-up, what the secure client does
// when a proxy is configured, so that nobody has to read a failed request to
// find out. The check at request time remains the authority: it honors
// NO_PROXY, which this one look cannot.
func warnIfProxyConfigured() {
	probe := &http.Request{URL: &url.URL{Scheme: "https", Host: "example.com"}}
	proxyURL, err := proxyFromEnvironment(probe)
	if err != nil || proxyURL == nil {
		return
	}
	log.Printf("WARNING: a proxy is configured (%s://%s). urusai does not send requests through a proxy, "+
		"because a proxy resolves host names itself and the public-address policy could be bypassed. "+
		"Every request to a host the proxy covers will fail. Unset HTTP_PROXY and HTTPS_PROXY to crawl.",
		proxyURL.Scheme, proxyURL.Host)
}

func newSecureHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Proxies perform their own DNS resolution and can reach different networks
	// than the local process. Fail closed when one is configured rather than
	// silently bypassing it or allowing proxy-side resolution to bypass the
	// IP policy enforced by dialPublicAddr.
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		proxyURL, err := proxyFromEnvironment(req)
		if err != nil {
			return nil, err
		}
		if proxyURL != nil {
			return nil, fmt.Errorf("HTTP(S)_PROXY is unsupported because proxy-side DNS resolution cannot enforce the public-IP policy")
		}
		return nil, nil
	}
	transport.DialContext = dialPublicAddr

	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("too many redirects")
			}
			if err := netpolicy.ValidateHTTPURL(req.URL.String()); err != nil {
				return fmt.Errorf("invalid redirect URL: %w", err)
			}
			if netpolicy.IsNonPublicIPLiteral(req.URL.Hostname()) {
				return fmt.Errorf("redirect to non-public IP address blocked")
			}
			return nil
		},
	}
}

// dialPublicAddr resolves and validates addresses immediately before dialing,
// then dials the validated IP literal. Pinning the connection to the validated
// address prevents DNS rebinding between policy evaluation and connect time.
func dialPublicAddr(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("split dial address %q: %w", addr, err)
	}

	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", host, err)
	}

	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	var dialErrors []error
	for _, ip := range ips {
		if !netpolicy.IsPublicIP(ip) {
			continue
		}
		if network == "tcp4" && ip.To4() == nil {
			continue
		}
		if network == "tcp6" && ip.To4() != nil {
			continue
		}

		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		dialErrors = append(dialErrors, err)
	}
	if len(dialErrors) > 0 {
		return nil, errors.Join(dialErrors...)
	}
	return nil, fmt.Errorf("no public IP address available for %q", host)
}

// Crawl starts the crawling process with concurrent workers.
func (c *Crawler) Crawl(ctx context.Context) {
	c.startTime = time.Now()

	var wg sync.WaitGroup
	for i := 0; i < c.config.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.worker(ctx)
		}()
	}
	wg.Wait()
}

// worker is the main loop for a single concurrent crawler. Every HTTP attempt
// is followed by pacing, including failures, so broken roots cannot become an
// uncontrolled request loop.
func (c *Crawler) worker(ctx context.Context) {
	consecutiveFailures := 0
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if c.isTimeoutReached() {
			return
		}

		rootURL := c.config.RootURLs[rand.N(len(c.config.RootURLs))]
		log.Printf("Starting with root URL: %s", rootURL)

		body, err := c.request(ctx, rootURL)
		retryAfter := retryAfterFor(err)
		var links []string
		if err != nil {
			consecutiveFailures++
			log.Printf("Error connecting to root URL %s: %v", rootURL, err)
		} else {
			links = c.extractURLs(body, rootURL)
			log.Printf("Found %d links from %s", len(links), rootURL)
			if len(links) == 0 {
				consecutiveFailures++
			} else {
				consecutiveFailures = 0
			}
		}

		if !c.pause(ctx, consecutiveFailures, retryAfter) {
			return
		}
		if err == nil && len(links) > 0 {
			c.browseFromLinks(ctx, links, c.config.MaxDepth)
		}
	}
}

// httpStatusError describes a non-success HTTP response.
type httpStatusError struct {
	statusCode int
	retryAfter time.Duration
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP status %d", e.statusCode)
}

func retryAfterFor(err error) time.Duration {
	var statusErr *httpStatusError
	if errors.As(err, &statusErr) {
		return statusErr.retryAfter
	}
	return 0
}

func parseRetryAfter(value string) time.Duration {
	if value == "" {
		return 0
	}

	var duration time.Duration
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds >= int(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		duration = time.Duration(seconds) * time.Second
	} else if when, err := http.ParseTime(value); err == nil {
		duration = time.Until(when)
		if duration < 0 {
			return 0
		}
	}

	if duration > maxRetryAfter {
		return maxRetryAfter
	}
	return duration
}

// request sends an HTTP request to the given URL with a random user agent.
func (c *Crawler) request(ctx context.Context, urlStr string) (string, error) {
	if err := netpolicy.ValidateHTTPURL(urlStr); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, "GET", urlStr, nil)
	if err != nil {
		return "", err
	}

	userAgent := c.config.UserAgents[rand.N(len(c.config.UserAgents))]
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", &httpStatusError{
			statusCode: resp.StatusCode,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	contentType := resp.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || (!strings.EqualFold(mediaType, "text/html") && !strings.EqualFold(mediaType, "application/xhtml+xml")) {
		return "", fmt.Errorf("unsupported content type %q", contentType)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, responseBodyLimit))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// normalizeLink converts relative URLs to absolute URLs.
func (c *Crawler) normalizeLink(link, rootURL string) string {
	if strings.HasPrefix(link, "//") {
		parsedRoot, err := url.Parse(rootURL)
		if err != nil {
			return ""
		}
		return parsedRoot.Scheme + ":" + link
	}

	parsedURL, err := url.Parse(link)
	if err != nil {
		return ""
	}

	if parsedURL.Scheme != "" {
		return link
	}

	base, err := url.Parse(rootURL)
	if err != nil {
		return ""
	}

	return base.ResolveReference(parsedURL).String()
}

// isValidURL checks if a URL has an HTTP(S) scheme and usable host.
func (c *Crawler) isValidURL(urlStr string) bool {
	return netpolicy.ValidateHTTPURL(urlStr) == nil
}

// isBlacklisted checks configured substring rules and the bounded transient
// blacklist. Configured entries are immutable after startup; transient entries
// have their own mutex-protected TTL cache.
func (c *Crawler) isBlacklisted(urlStr string) bool {
	for suffix := range c.config.Blacklist {
		if strings.Contains(urlStr, suffix) {
			return true
		}
	}
	return c.transientBlacklist.contains(urlStr)
}

// shouldAcceptURL checks if a URL should be accepted for crawling. Network
// policy is intentionally enforced by the secure dialer rather than performing
// one DNS lookup for every extracted href.
func (c *Crawler) shouldAcceptURL(urlStr string) bool {
	return urlStr != "" && c.isValidURL(urlStr) && !c.isBlacklisted(urlStr)
}

// extractURLs extracts a capped, deduplicated set of URLs from an HTML body.
func (c *Crawler) extractURLs(body, rootURL string) []string {
	matches := hrefRegex.FindAllStringSubmatch(body, -1)

	urls := make([]string, 0, min(len(matches), maxExtractedLinks))
	seen := make(map[string]struct{}, min(len(matches), maxExtractedLinks))
	for _, match := range matches {
		if len(urls) >= maxExtractedLinks {
			break
		}
		if len(match) <= 1 || strings.HasPrefix(match[1], "#") {
			continue
		}

		normalizedURL := c.normalizeLink(match[1], rootURL)
		if !c.shouldAcceptURL(normalizedURL) {
			continue
		}
		if _, exists := seen[normalizedURL]; exists {
			continue
		}
		seen[normalizedURL] = struct{}{}
		urls = append(urls, normalizedURL)
	}

	return urls
}

type transientBlacklist struct {
	mu         sync.Mutex
	entries    map[string]time.Time
	maxEntries int
	ttl        time.Duration
}

func newTransientBlacklist(maxEntries int, ttl time.Duration) *transientBlacklist {
	return &transientBlacklist{
		entries:    make(map[string]time.Time),
		maxEntries: maxEntries,
		ttl:        ttl,
	}
}

func (b *transientBlacklist) add(link string) {
	now := time.Now()
	expires := now.Add(b.ttl)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.cleanupLocked(now)
	if len(b.entries) >= b.maxEntries {
		var oldestLink string
		var oldestExpiry time.Time
		first := true
		for existingLink, expiry := range b.entries {
			if first || expiry.Before(oldestExpiry) {
				oldestLink = existingLink
				oldestExpiry = expiry
				first = false
			}
		}
		delete(b.entries, oldestLink)
	}
	b.entries[link] = expires
}

func (b *transientBlacklist) contains(link string) bool {
	now := time.Now()

	b.mu.Lock()
	defer b.mu.Unlock()
	expiry, exists := b.entries[link]
	if !exists {
		return false
	}
	if now.After(expiry) {
		delete(b.entries, link)
		return false
	}
	return true
}

func (b *transientBlacklist) cleanupLocked(now time.Time) {
	for link, expiry := range b.entries {
		if now.After(expiry) {
			delete(b.entries, link)
		}
	}
}

// browseFromLinks browses from a worker-local set of links iteratively.
func (c *Crawler) browseFromLinks(ctx context.Context, links []string, maxDepth int) {
	consecutiveFailures := 0
	for depth := 0; depth < maxDepth; depth++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if len(links) == 0 || c.isTimeoutReached() {
			return
		}

		randomIndex := rand.N(len(links))
		randomLink := links[randomIndex]
		links = removeLinkAt(links, randomIndex)

		log.Printf("Visiting %s (depth: %d)", randomLink, depth)
		body, err := c.request(ctx, randomLink)
		retryAfter := retryAfterFor(err)
		if err != nil {
			consecutiveFailures++
			c.transientBlacklist.add(randomLink)
			log.Printf("Error visiting %s: %v", randomLink, err)
		} else {
			subLinks := c.extractURLs(body, randomLink)
			log.Printf("Found %d links from %s", len(subLinks), randomLink)
			if len(subLinks) == 0 {
				consecutiveFailures++
				c.transientBlacklist.add(randomLink)
			} else {
				consecutiveFailures = 0
				links = mergeLinks(links, subLinks, randomLink, maxQueuedLinks)
			}
		}

		if !c.pause(ctx, consecutiveFailures, retryAfter) {
			return
		}
	}
}

func removeLinkAt(links []string, index int) []string {
	return append(links[:index], links[index+1:]...)
}

func mergeLinks(existing, additions []string, skip string, maxLinks int) []string {
	seen := make(map[string]struct{}, len(existing)+len(additions))
	for _, link := range existing {
		seen[link] = struct{}{}
	}
	for _, link := range additions {
		if len(existing) >= maxLinks {
			break
		}
		if link == skip {
			continue
		}
		if _, exists := seen[link]; exists {
			continue
		}
		seen[link] = struct{}{}
		existing = append(existing, link)
	}
	return existing
}

func (c *Crawler) randomSleepDuration() time.Duration {
	return time.Duration(rand.IntN(c.config.MaxSleep-c.config.MinSleep+1)+c.config.MinSleep) * time.Second
}

func (c *Crawler) backoffDuration(consecutiveFailures int, retryAfter time.Duration) time.Duration {
	duration := c.randomSleepDuration()
	if duration <= 0 || duration > maxRetryAfter {
		duration = maxRetryAfter
	}
	for i := 1; i < consecutiveFailures; i++ {
		if duration >= maxBackoff/2 {
			duration = maxBackoff
			break
		}
		duration *= 2
	}
	if retryAfter > duration {
		duration = retryAfter
	}
	if duration > maxRetryAfter {
		duration = maxRetryAfter
	}
	return duration
}

func (c *Crawler) pause(ctx context.Context, consecutiveFailures int, retryAfter time.Duration) bool {
	duration := c.backoffDuration(consecutiveFailures, retryAfter)
	if consecutiveFailures > 0 {
		log.Printf("Backing off for %v after %d consecutive failure(s)", duration, consecutiveFailures)
	} else {
		log.Printf("Sleeping for %v", duration)
	}

	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// isTimeoutReached checks if the timeout has been reached.
func (c *Crawler) isTimeoutReached() bool {
	if c.config.Timeout == 0 {
		return false
	}

	timeoutDuration := time.Duration(c.config.Timeout) * time.Second
	return time.Since(c.startTime) > timeoutDuration
}
