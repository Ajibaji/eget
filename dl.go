package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zyedidia/eget/home"
)

func tokenFrom(s string) (string, error) {
	if strings.HasPrefix(s, "@") {
		f, err := home.Expand(s[1:])
		if err != nil {
			return "", err
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return s, nil
}

var ErrNoToken = errors.New("no github token")

func getGithubToken() (string, error) {
	if os.Getenv("EGET_GITHUB_TOKEN") != "" {
		return tokenFrom(os.Getenv("EGET_GITHUB_TOKEN"))
	}
	if os.Getenv("GITHUB_TOKEN") != "" {
		return tokenFrom(os.Getenv("GITHUB_TOKEN"))
	}
	return "", ErrNoToken
}

// the token is looked up once per run so a bad token file warns only once
var (
	tokenOnce sync.Once
	token     string
	tokenErr  error
)

func SetAuthHeader(req *http.Request) *http.Request {
	tokenOnce.Do(func() {
		token, tokenErr = getGithubToken()
		if tokenErr != nil && !errors.Is(tokenErr, ErrNoToken) {
			fmt.Fprintln(warnOut, "warning: not using github token:", tokenErr)
		}
	})

	if req.URL.Scheme == "https" && req.Host == "api.github.com" && tokenErr == nil {
		if opts.DisableSSL {
			fmt.Fprintln(os.Stderr, "error: cannot use GitHub token if SSL verification is disabled")
			os.Exit(1)
		}
		req.Header.Set("Authorization", fmt.Sprintf("token %s", token))
	}

	return req
}

// client is built on first use, after opts (DisableSSL) has been set, and
// reused so connections are kept alive across requests.
var client *http.Client

func httpClient() *http.Client {
	if client == nil {
		client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			TLSClientConfig:       &tls.Config{InsecureSkipVerify: opts.DisableSSL},
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: stallTimeout,
			MaxIdleConnsPerHost:   maxSegments,
		}}
	}
	return client
}

func Get(url string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)

	if err != nil {
		return nil, err
	}

	req = SetAuthHeader(req)

	return httpClient().Do(req)
}

type RateLimitJson struct {
	Resources map[string]RateLimit
}

type RateLimit struct {
	Limit     int
	Remaining int
	Reset     int64
}

func (r RateLimit) ResetTime() time.Time {
	return time.Unix(r.Reset, 0)
}

func (r RateLimit) String() string {
	now := time.Now()
	rtime := r.ResetTime()
	if rtime.Before(now) {
		return fmt.Sprintf("Limit: %d, Remaining: %d, Reset: %v", r.Limit, r.Remaining, rtime)
	} else {
		return fmt.Sprintf(
			"Limit: %d, Remaining: %d, Reset: %v (%v)",
			r.Limit, r.Remaining, rtime, rtime.Sub(now).Round(time.Second),
		)
	}
}

func GetRateLimit() (RateLimit, error) {
	url := "https://api.github.com/rate_limit"
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return RateLimit{}, err
	}

	req = SetAuthHeader(req)

	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := httpClient().Do(req)
	if err != nil {
		return RateLimit{}, err
	}

	defer resp.Body.Close()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return RateLimit{}, err
	}

	var parsed RateLimitJson
	err = json.Unmarshal(b, &parsed)

	return parsed.Resources["core"], err
}

// downloadSink receives the progress of a download.
type downloadSink interface {
	Total(n int64) // -1 if unknown
	io.Writer      // downloaded bytes
}

const (
	segmentThreshold = 16 << 20 // files at least this big are downloaded in segments
	segmentMinSize   = 8 << 20
	maxSegments      = 4
	segmentRetries   = 3
)

// stallTimeout is how long a download may go without receiving any data
// before its connection is dropped (and, where possible, resumed).
var stallTimeout = 30 * time.Second

var errStalled = errors.New("download stalled")

// stallGuard wraps body so that the request is cancelled (via cancel) if no
// data is read for stallTimeout. Reads after a stall return errStalled.
type stallGuard struct {
	body    io.Reader
	timer   *time.Timer
	stalled atomic.Bool
}

func newStallGuard(body io.Reader, cancel context.CancelFunc) *stallGuard {
	g := &stallGuard{body: body}
	g.timer = time.AfterFunc(stallTimeout, func() {
		g.stalled.Store(true)
		cancel()
	})
	return g
}

func (g *stallGuard) Read(b []byte) (int, error) {
	n, err := g.body.Read(b)
	if n > 0 {
		g.timer.Reset(stallTimeout)
	}
	if err != nil && g.stalled.Load() {
		err = fmt.Errorf("%w: no data received for %v", errStalled, stallTimeout)
	}
	return n, err
}

func (g *stallGuard) Stop() { g.timer.Stop() }

// Download the file at 'url' and write it to 'out', reporting progress to
// 'sink'. If the server supports range requests, large files are fetched as
// several segments in parallel, and a segment whose connection drops is
// resumed where it left off.
func Download(url string, out io.Writer, sink downloadSink) error {
	if IsLocalFile(url) {
		f, err := os.Open(url)
		if err != nil {
			return err
		}
		defer f.Close()
		if fi, err := f.Stat(); err == nil {
			sink.Total(fi.Size())
		}
		_, err = io.Copy(out, io.TeeReader(f, sink))
		return err
	}

	// ask for the whole file as a range: a 206 response tells us the size and
	// that the server can serve the remaining segments in parallel
	firstCtx, firstCancel := context.WithCancel(context.Background())
	defer firstCancel()
	req, err := http.NewRequestWithContext(firstCtx, "GET", url, nil)
	if err != nil {
		return err
	}
	req = SetAuthHeader(req)
	req.Header.Set("Range", "bytes=0-")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body := newStallGuard(resp.Body, firstCancel)
	defer body.Stop()

	switch resp.StatusCode {
	case http.StatusOK:
		// no range support: plain download
		sink.Total(resp.ContentLength)
		_, err = io.Copy(out, io.TeeReader(body, sink))
		return err
	case http.StatusPartialContent:
	case http.StatusRequestedRangeNotSatisfiable:
		// an empty file
		sink.Total(0)
		return nil
	default:
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		return fmt.Errorf("download error: %d: %s", resp.StatusCode, body)
	}

	total, ok := contentRangeTotal(resp.Header.Get("Content-Range"))
	if !ok {
		sink.Total(resp.ContentLength)
		_, err = io.Copy(out, io.TeeReader(body, sink))
		return err
	}
	sink.Total(total)

	n := int64(1)
	if total >= segmentThreshold {
		n = total / segmentMinSize
		if n > maxSegments {
			n = maxSegments
		}
	}
	buf := make([]byte, total)
	segment := total / n

	// segments are requested from the final URL, after any redirects
	finalURL := resp.Request.URL.String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := int64(1); i < n; i++ {
		start, end := i*segment, (i+1)*segment
		if i == n-1 {
			end = total
		}
		wg.Add(1)
		go func(i, start, end int64) {
			defer wg.Done()
			if errs[i] = fetchRange(ctx, finalURL, buf[start:end], start, sink); errs[i] != nil {
				cancel()
			}
		}(i, start, end)
	}

	// the first segment comes from the response we already have
	end := segment
	if n == 1 {
		end = total
	}
	got, err := io.ReadFull(io.TeeReader(body, sink), buf[:end])
	body.Stop()
	resp.Body.Close()
	if err != nil {
		err = fetchRange(ctx, finalURL, buf[got:end], int64(got), sink)
	}
	errs[0] = err
	if err != nil {
		cancel()
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	_, err = out.Write(buf)
	return err
}

// fetchRange downloads len(dst) bytes starting at offset off into dst,
// resuming after partial reads and retrying failed requests.
func fetchRange(ctx context.Context, url string, dst []byte, off int64, sink downloadSink) error {
	got := 0
	for attempt := 0; ; attempt++ {
		before := got
		err := func() error {
			reqCtx, reqCancel := context.WithCancel(ctx)
			defer reqCancel()
			req, err := http.NewRequestWithContext(reqCtx, "GET", url, nil)
			if err != nil {
				return err
			}
			req = SetAuthHeader(req)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off+int64(got), off+int64(len(dst))-1))
			req.Header.Set("Accept-Encoding", "identity")
			resp, err := httpClient().Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusPartialContent {
				return fmt.Errorf("download error: range request returned %d", resp.StatusCode)
			}
			body := newStallGuard(resp.Body, reqCancel)
			defer body.Stop()
			n, err := io.ReadFull(io.TeeReader(body, sink), dst[got:])
			got += n
			return err
		}()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return err
		}
		if got > before {
			attempt = 0 // only consecutive failures without progress count
		} else if attempt >= segmentRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 500 * time.Millisecond):
		}
	}
}

// contentRangeTotal parses the complete length from "bytes 0-99/1234".
func contentRangeTotal(h string) (int64, bool) {
	i := strings.LastIndexByte(h, '/')
	if !strings.HasPrefix(h, "bytes ") || i < 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(h[i+1:], 10, 64)
	return n, err == nil && n >= 0
}
