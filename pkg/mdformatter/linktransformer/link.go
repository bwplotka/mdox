// Copyright (c) Bartłomiej Płotka @bwplotka
// Licensed under the Apache License 2.0.

package linktransformer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bwplotka/mdox/pkg/cache"
	"github.com/bwplotka/mdox/pkg/mdformatter"
	"github.com/efficientgo/core/merrors"
	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/gocolly/colly/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var remoteLinkPrefixRe = regexp.MustCompile(`^http[s]?://`)

type LookupError error

var (
	FileNotFoundErr = LookupError(errors.New("file not found"))
	IDNotFoundErr   = LookupError(errors.New("file exists, but does not have such id"))
)

type linktransformerMetrics struct {
	localLinksChecked     prometheus.Counter
	remoteLinksChecked    prometheus.Counter
	roundTripVisitedLinks prometheus.Counter
	roundTripCachedLinks  prometheus.Counter
	githubSkippedLinks    prometheus.Counter
	ignoreSkippedLinks    prometheus.Counter

	collyRequests         *prometheus.CounterVec
	collyPerDomainLatency *prometheus.HistogramVec
}

func newLinktransformerMetrics(reg *prometheus.Registry) *linktransformerMetrics {
	l := &linktransformerMetrics{}

	l.localLinksChecked = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mdox_local_links_total",
		Help: "The total number of local links which were checked",
	})
	l.remoteLinksChecked = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mdox_remote_links_total",
		Help: "The total number of remote links which were checked",
	})
	l.roundTripVisitedLinks = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mdox_round_trip_visited_links_total",
		Help: "The total number of links which were roundtrip checked",
	})
	l.roundTripCachedLinks = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mdox_round_trip_cached_links_total",
		Help: "The total number of links which cached in SQLite db",
	})
	l.githubSkippedLinks = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mdox_github_skipped_links_total",
		Help: "The total number of links which were github checked",
	})
	l.ignoreSkippedLinks = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "mdox_ignore_skipped_links_total",
		Help: "The total number of links which were ignore checked",
	})

	l.collyRequests = prometheus.NewCounterVec(
		prometheus.CounterOpts{Name: "mdox_colly_requests_total"},
		[]string{},
	)
	l.collyPerDomainLatency = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{Name: "mdox_colly_per_domain_latency", Buckets: prometheus.DefBuckets},
		[]string{"domain"},
	)

	if reg != nil {
		reg.MustRegister(l.localLinksChecked, l.remoteLinksChecked, l.roundTripVisitedLinks, l.roundTripCachedLinks, l.githubSkippedLinks, l.ignoreSkippedLinks, l.collyRequests, l.collyPerDomainLatency)
	}
	return l
}

const (
	originalURLKey     = "originalURLKey"
	numberOfRetriesKey = "retryKey"

	maxRetries    = 3
	maxRetryDelay = time.Minute
)

type chain struct {
	chain []mdformatter.LinkTransformer
}

func NewChain(c ...mdformatter.LinkTransformer) mdformatter.LinkTransformer {
	return &chain{chain: c}
}

func (l *chain) TransformDestination(ctx mdformatter.SourceContext, destination []byte) (_ []byte, err error) {
	for _, c := range l.chain {
		destination, err = c.TransformDestination(ctx, destination)
		if err != nil {
			return nil, err
		}
	}
	return destination, nil
}

func (l *chain) Close(ctx mdformatter.SourceContext) error {
	errs := merrors.New()
	for _, c := range l.chain {
		errs.Add(c.Close(ctx))
	}
	return errs.Err()
}

type localizer struct {
	address   *regexp.Regexp
	anchorDir string

	localLinksByFile localLinksCache

	logger log.Logger
}

// NewLocalizer returns mdformatter.LinkTransformer that transforms links that matches address via given regexp to local markdown file path (if exists).
func NewLocalizer(logger log.Logger, address *regexp.Regexp, anchorDir string) mdformatter.LinkTransformer {
	return &localizer{logger: logger, address: address, anchorDir: anchorDir, localLinksByFile: map[string]*[]string{}}
}

func (l *localizer) TransformDestination(ctx mdformatter.SourceContext, destination []byte) (_ []byte, err error) {
	matches := remoteLinkPrefixRe.FindAllIndex(destination, 1)
	if matches != nil {
		// URLs. Remove http/https prefix.
		newDest := string(destination[matches[0][1]:])
		// NOTE: We don't check if passed regexp does not make sense (it's empty string etc).
		matches = l.address.FindAllStringIndex(newDest, 1)
		if matches == nil {
			return destination, nil
		}

		// Remove matched address.
		newDest = filepath.Join(l.anchorDir, newDest[matches[0][1]:])
		if err := l.localLinksByFile.Lookup(newDest); err != nil {
			level.Debug(l.logger).Log("msg", "attempted localization failed, no such local link; skipping", "err", err)
			return destination, nil
		}
		// NOTE: This assumes GetAnchorDir was used, so we validated if docPath is in the path of anchorDir.
		return absLinkToRelLink(newDest, ctx.Filepath)
	}

	// Relative or absolute path.
	newDest := absLocalLink(l.anchorDir, ctx.Filepath, string(destination))

	if err := l.localLinksByFile.Lookup(newDest); err != nil {
		level.Debug(l.logger).Log("msg", "attempted localization failed, no such local link; skipping", "err", err)
		return destination, nil
	}
	// NOTE: This assumes GetAnchorDir was used, so we validated if docPath is in the path of anchorDir.
	return absLinkToRelLink(newDest, ctx.Filepath)
}

func (l *localizer) Close(mdformatter.SourceContext) error { return nil }

type validator struct {
	logger         log.Logger
	anchorDir      string
	validateConfig Config

	localLinks  localLinksCache
	rMu         sync.RWMutex
	remoteLinks map[string]error
	c           *colly.Collector
	storage     *cache.SQLite3Storage

	futureMu    sync.Mutex
	destFutures map[futureKey]*futureResult

	l *linktransformerMetrics
}

type futureKey struct {
	filepath, dest, lineNumbers string
}

type futureResult struct {
	// function giving result, promised after colly.Wait.
	resultFn func() error
	cases    int
}

func newHTTPTransport(config Config) *http.Transport {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 5 * time.Second,
		DialContext: (&net.Dialer{
			Timeout:   100 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}
	if config.HostMaxConns != nil {
		transport.MaxConnsPerHost = *config.HostMaxConns
	}
	if config.Timeout != "" {
		transport.ResponseHeaderTimeout = config.timeout
	}
	return transport
}

// NewValidator returns mdformatter.LinkTransformer that crawls all links.
// TODO(bwplotka): Add optimization and debug modes - this is the main source of latency and pain.
func NewValidator(ctx context.Context, logger log.Logger, linksValidateConfig []byte, anchorDir string, storage *cache.SQLite3Storage, reg *prometheus.Registry) (mdformatter.LinkTransformer, error) {
	var err error
	config := Config{}
	if string(linksValidateConfig) != "" {
		config, err = ParseConfig(linksValidateConfig)
		if err != nil {
			return nil, err
		}
	}

	linktransformerMetrics := newLinktransformerMetrics(reg)
	transport := newHTTPTransport(config)
	// remoteLinks deduplicates destinations so Colly can revisit redirect targets.
	v := &validator{
		logger:         logger,
		anchorDir:      anchorDir,
		validateConfig: config,
		localLinks:     map[string]*[]string{},
		remoteLinks:    map[string]error{},
		c:              colly.NewCollector(colly.Async(), colly.StdlibContext(ctx), colly.AllowURLRevisit()),
		storage:        nil,
		destFutures:    map[futureKey]*futureResult{},
		l:              linktransformerMetrics,
	}

	if config.Timeout != "" {
		v.c.SetRequestTimeout(config.timeout)
	}
	// Install the transport once to avoid races between async requests.
	v.c.WithTransport(promhttp.InstrumentRoundTripperCounter(
		linktransformerMetrics.collyRequests,
		// Observe duration directly instead of using promhttp.InstrumentRoundTripperDuration
		// because the domain label depends on each request's URL host.
		promhttp.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
			start := time.Now()
			resp, err := transport.RoundTrip(r)
			if err == nil {
				linktransformerMetrics.collyPerDomainLatency.WithLabelValues(r.URL.Host).Observe(time.Since(start).Seconds())
			}
			return resp, err
		}),
	))

	if v.validateConfig.Cache.IsSet() && storage != nil {
		v.storage = storage
		if err = v.storage.Init(v.validateConfig.Cache.Validity, v.validateConfig.Cache.Jitter); err != nil {
			return nil, err
		}
	}

	limitRule := &colly.LimitRule{
		DomainGlob:  "*",
		Parallelism: 100,
	}
	if config.Parallelism > 0 {
		limitRule.Parallelism = config.Parallelism
	}
	if config.RandomDelay != "" {
		limitRule.RandomDelay = config.randomDelay
	}
	if err := v.c.Limit(limitRule); err != nil {
		return nil, err
	}
	v.c.OnRequest(func(request *colly.Request) {
		v.rMu.Lock()
		defer v.rMu.Unlock()
		// Retries after redirects reuse the context but may have a different URL.
		if request.Ctx.Get(originalURLKey) == "" {
			request.Ctx.Put(originalURLKey, request.URL.String())
		}
	})
	v.c.OnScraped(func(response *colly.Response) {
		v.rMu.Lock()
		defer v.rMu.Unlock()
		if v.storage != nil {
			if err := v.storage.CacheURL(response.Ctx.Get(originalURLKey)); err != nil {
				v.remoteLinks[response.Ctx.Get(originalURLKey)] = fmt.Errorf("remote link not saved to cache %v: %w", response.Ctx.Get(originalURLKey), err)
			}
		}
		v.remoteLinks[response.Ctx.Get(originalURLKey)] = nil
	})
	v.c.OnError(func(response *colly.Response, err error) {
		shouldRetry, backoff := v.recordError(response, err)
		if !shouldRetry {
			return
		}

		// Stop canceled timers explicitly for Go versions before 1.23.
		timer := time.NewTimer(backoff)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-v.c.Context.Done():
		}
		if ctxErr := v.c.Context.Err(); ctxErr != nil {
			v.rMu.Lock()
			v.remoteLinks[response.Ctx.Get(originalURLKey)] = fmt.Errorf(
				"%q not accessible, status code %v, canceled during backoff: %w",
				response.Ctx.Get(originalURLKey), response.StatusCode, ctxErr)
			v.rMu.Unlock()
			return
		}

		if retryErr := response.Request.Retry(); retryErr != nil {
			v.rMu.Lock()
			v.remoteLinks[response.Ctx.Get(originalURLKey)] = fmt.Errorf("remote link retry %v: %w", response.Ctx.Get(originalURLKey), retryErr)
			v.rMu.Unlock()
		}
	})
	return v, nil
}

// recordError evaluates a failed request and decides whether to retry.
// It returns (true, backoff) when a retry is warranted.
// Map writes happen under rMu so the caller can sleep without holding the lock.
func (v *validator) recordError(response *colly.Response, err error) (bool, time.Duration) {
	v.rMu.Lock()
	defer v.rMu.Unlock()

	originalURL := response.Ctx.Get(originalURLKey)
	if ctxErr := v.c.Context.Err(); ctxErr != nil {
		v.remoteLinks[originalURL] = fmt.Errorf("%q not accessible, status code %v: %w", originalURL, response.StatusCode, ctxErr)
		return false, 0
	}
	retries, _ := strconv.Atoi(response.Ctx.Get(numberOfRetriesKey))

	switch response.StatusCode {
	// Status 0 represents a transport error. HTTP redirects are followed by the client.
	case 0, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		if retries < maxRetries {
			backoff := time.Duration(1<<uint(retries+1)) * time.Second
			delay, delayErr := retryDelay(response, backoff)
			if delayErr != nil {
				v.remoteLinks[originalURL] = fmt.Errorf("%q not accessible, status code %v, %v: %w", originalURL, response.StatusCode, delayErr, err)
				return false, 0
			}
			response.Ctx.Put(numberOfRetriesKey, strconv.Itoa(retries+1))
			return true, delay
		}
		v.remoteLinks[originalURL] = fmt.Errorf("%q not accessible, status code %v after %d retries: %w", originalURL, response.StatusCode, retries, err)

	default:
		v.remoteLinks[originalURL] = fmt.Errorf("%q not accessible; status code %v: %w", originalURL, response.StatusCode, err)
	}

	return false, 0
}

// retryDelay honors Retry-After without shortening the exponential backoff.
// Delays exceeding maxRetryDelay are rejected.
func retryDelay(response *colly.Response, backoff time.Duration) (time.Duration, error) {
	if response.Headers == nil {
		return backoff, nil
	}
	retryAfter := response.Headers.Get("Retry-After")
	var delay time.Duration
	// Limit the parsed integer to avoid overflowing time.Duration when converting seconds.
	if seconds, err := strconv.ParseUint(retryAfter, 10, 32); err == nil || errors.Is(err, strconv.ErrRange) {
		delay = time.Duration(seconds) * time.Second
	} else if retryAt, err := http.ParseTime(retryAfter); err == nil {
		delay = time.Until(retryAt)
	}
	if delay > maxRetryDelay {
		return 0, fmt.Errorf("Retry-After %q exceeds maximum delay %v", retryAfter, maxRetryDelay)
	}
	if delay > backoff {
		return delay, nil
	}
	return backoff, nil
}

// MustNewValidator returns mdformatter.LinkTransformer that crawls all links.
func MustNewValidator(logger log.Logger, linksValidateConfig []byte, anchorDir string, storage *cache.SQLite3Storage) mdformatter.LinkTransformer {
	v, err := NewValidator(context.TODO(), logger, linksValidateConfig, anchorDir, storage, nil)
	if err != nil {
		panic(err)
	}
	return v
}

func (v *validator) TransformDestination(ctx mdformatter.SourceContext, destination []byte) (_ []byte, err error) {
	v.visit(ctx.Filepath, string(destination), ctx.LineNumbers)
	return destination, nil
}

func (v *validator) Close(ctx mdformatter.SourceContext) error {
	v.c.Wait()

	var keys []futureKey
	for k := range v.destFutures {
		if k.filepath != ctx.Filepath {
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i].filepath+keys[i].dest > keys[j].filepath+keys[j].dest
	})

	merr := merrors.New()
	base, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working dir: %w", err)
	}
	path, err := filepath.Rel(base, ctx.Filepath)
	if err != nil {
		return fmt.Errorf("find relative path: %w", err)
	}

	for _, k := range keys {
		f := v.destFutures[k]
		if err := f.resultFn(); err != nil {
			if f.cases == 1 {
				merr.Add(fmt.Errorf("%v:%v: %w", path, k.lineNumbers, err))
				continue
			}
			merr.Add(fmt.Errorf("%v:%v (%v occurrences): %w", path, k.lineNumbers, f.cases, err))
		}
	}
	return merr.Err()
}

func (v *validator) visit(filepath string, dest string, lineNumbers string) {
	v.futureMu.Lock()
	defer v.futureMu.Unlock()
	k := futureKey{filepath: filepath, dest: dest, lineNumbers: lineNumbers}
	if _, ok := v.destFutures[k]; ok {
		v.destFutures[k].cases++
		return
	}
	v.destFutures[k] = &futureResult{cases: 1, resultFn: func() error { return nil }}
	if !v.validateConfig.ExplicitLocalValidators {
		matches := remoteLinkPrefixRe.FindAllStringIndex(dest, 1)
		if matches == nil {
			_, _ = LocalValidator{}.IsValid(k, v)
			return
		}
		v.l.remoteLinksChecked.Inc()
	}

	// TODO: Capture error?
	validator := v.validateConfig.GetValidatorForURL(dest)
	if validator != nil {
		_, _ = validator.IsValid(k, v)
		return
	}

}

type localLinksCache map[string]*[]string

// Lookup looks for given link in local anchorDir. It returns error if link can't be found.
func (l localLinksCache) Lookup(absLink string) error {
	splitWith := "#"
	if strings.Contains(absLink, "/#") {
		splitWith = "/#"
	}

	absLinkSplit := strings.Split(absLink, splitWith)
	ids, ok := l[absLinkSplit[0]]
	if !ok {
		if err := l.addRelLinks(absLinkSplit[0]); err != nil {
			return err
		}
		ids = l[absLinkSplit[0]]
	}
	if ids == nil {
		return fmt.Errorf("%v: %w", absLinkSplit[0], FileNotFoundErr)
	}

	if len(absLinkSplit) == 1 {
		return nil
	}

	// Match the casing used by toHeaderID without changing the file path.
	fragment := strings.ToLower(absLinkSplit[1])
	for _, id := range *ids {
		if id == fragment {
			return nil
		}
	}
	return fmt.Errorf("link %v, existing ids: %v: %w", absLink, *ids, IDNotFoundErr)
}

func (l localLinksCache) addRelLinks(localLink string) error {
	// Add item for negative caching.
	l[localLink] = nil

	st, err := os.Stat(localLink)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to stat %v: %w", localLink, err)
	}

	if st.IsDir() {
		// Dir present, cache presence.
		ids := make([]string, 0)
		l[localLink] = &ids
		return nil
	}

	file, err := os.Open(localLink)
	if err != nil {
		return fmt.Errorf("failed to open file %v: %w", localLink, err)
	}
	defer file.Close()

	// File present, cache presence.
	ids := make([]string, 0)
	idDup := map[string]struct{}{}
	reader := bufio.NewReader(file)

	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if err != io.EOF {
				return fmt.Errorf("failed to read file %v: %w", localLink, err)
			}
			break
		}

		if !bytes.HasPrefix(line, []byte("#")) {
			if err == io.EOF {
				break
			}
			continue
		}

		headerID := toHeaderID(line)
		uniqueID := headerID
		for i := 1; ; i++ {
			if _, exists := idDup[uniqueID]; !exists {
				break
			}
			uniqueID = fmt.Sprintf("%s-%d", headerID, i)
		}
		idDup[uniqueID] = struct{}{}
		ids = append(ids, uniqueID)

		if err == io.EOF {
			break
		}
	}

	l[localLink] = &ids
	return nil
}

var punctuationRe = regexp.MustCompile(`[^\p{L}\p{N}\p{M}-# ]`)

func toHeaderID(header []byte) string {
	clean := punctuationRe.ReplaceAll(header, nil)
	text := bytes.TrimLeft(bytes.ToLower(clean), "# ")

	var id []byte
	for _, r := range string(text) {
		switch r {
		case '{':
			return string(id)
		case ' ', '-', '\n', '\r':
			id = append(id, '-')
		default:
			id = append(id, string(r)...)
		}
	}
	return strings.Trim(string(id), "-")
}

func absLocalLink(anchorDir string, docPath string, destination string) string {
	newDest := destination
	switch {
	case filepath.IsAbs(destination):
		return filepath.Join(anchorDir, destination[1:])
	case destination == ".":
		newDest = filepath.Base(docPath)
	case strings.HasPrefix(destination, "#"):
		newDest = filepath.Base(docPath) + destination
	case strings.Contains(destination, "/#"):
		destination = strings.Replace(destination, "/#", "#", 1)
		return filepath.Join(anchorDir, destination)
	}
	return filepath.Join(filepath.Dir(docPath), newDest)
}

func absLinkToRelLink(absLink string, docPath string) ([]byte, error) {
	absLinkSplit := strings.Split(absLink, "#")
	rel, err := filepath.Rel(filepath.Dir(docPath), absLinkSplit[0])
	if err != nil {
		return nil, err
	}

	if rel == filepath.Base(docPath) {
		rel = "."
	}

	if len(absLinkSplit) == 1 {
		return []byte(rel), nil
	}

	if rel != "." {
		return append([]byte(rel), append([]byte{'#'}, absLinkSplit[1]...)...), nil
	}
	return append([]byte{'#'}, absLinkSplit[1]...), nil
}
