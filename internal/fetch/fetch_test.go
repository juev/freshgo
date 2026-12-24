package fetch

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newClient returns a client that may reach the given test servers, which
// all listen on loopback.
func newClient(t *testing.T, o Options, servers ...*httptest.Server) *Client {
	t.Helper()
	for _, s := range servers {
		o.Allowlist = append(o.Allowlist, hostOf(s))
	}
	if o.UserAgent == "" {
		o.UserAgent = "freshgo/test"
	}
	c, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func hostOf(s *httptest.Server) string {
	u, _ := url.Parse(s.URL)
	return u.Host
}

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s
}

func TestFetchSendsDefaults(t *testing.T) {
	var got http.Header
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
		_, _ = io.WriteString(w, "<feed/>")
	})
	c := newClient(t, Options{}, s)

	res, err := c.Fetch(context.Background(), Request{URL: s.URL + "/atom.xml", Accept: AcceptFeed})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(res.Body) != "<feed/>" || res.NotModified {
		t.Errorf("body %q, not modified %v", res.Body, res.NotModified)
	}
	if res.URL != s.URL+"/atom.xml" || res.PermanentURL != "" {
		t.Errorf("URL %q, permanent %q", res.URL, res.PermanentURL)
	}
	if ct := res.Header.Get("Content-Type"); ct != "application/atom+xml; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
	if got.Get("Accept") != AcceptFeed || got.Get("User-Agent") != "freshgo/test" {
		t.Errorf("request headers: Accept %q, User-Agent %q", got.Get("Accept"), got.Get("User-Agent"))
	}
	if got.Get("Authorization") != "" || got.Get("Cookie") != "" || got.Get("If-None-Match") != "" {
		t.Errorf("unexpected request headers: %v", got)
	}
}

func TestConditionalRequest(t *testing.T) {
	const etag, modified = `"v1"`, "Tue, 06 Oct 2026 10:00:00 GMT"
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", modified)
		if r.Header.Get("If-None-Match") == etag || r.Header.Get("If-Modified-Since") == modified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = io.WriteString(w, "content")
	})
	c := newClient(t, Options{}, s)

	first, err := c.Fetch(context.Background(), Request{URL: s.URL})
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	if first.NotModified || first.Header.Get("ETag") != etag || first.Header.Get("Last-Modified") != modified {
		t.Fatalf("first response: not modified %v, headers %v", first.NotModified, first.Header)
	}
	for name, req := range map[string]Request{
		"etag":          {URL: s.URL, ETag: etag},
		"last modified": {URL: s.URL, LastModified: modified},
	} {
		res, err := c.Fetch(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !res.NotModified || len(res.Body) != 0 {
			t.Errorf("%s: not modified %v, body %q", name, res.NotModified, res.Body)
		}
	}
	res, err := c.Fetch(context.Background(), Request{URL: s.URL, ETag: `"v0"`})
	if err != nil || res.NotModified || string(res.Body) != "content" {
		t.Errorf("stale validator: %v, %+v", err, res)
	}
}

// chain serves /0, /1, … where step i answers with statuses[i] and points at
// the next step; the step after the last status answers 200.
func chain(t *testing.T, statuses ...int) *httptest.Server {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		var i int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &i)
		if i < len(statuses) {
			w.Header().Set("Location", fmt.Sprintf("/%d", i+1))
			w.WriteHeader(statuses[i])
			return
		}
		_, _ = io.WriteString(w, "end")
	})
}

func TestRedirectPermanentURL(t *testing.T) {
	tests := []struct {
		name      string
		statuses  []int
		permanent string
	}{
		{"none", nil, ""},
		{"single 301", []int{301}, "/1"},
		{"single 308", []int{308}, "/1"},
		{"chain of permanent", []int{301, 308, 301}, "/3"},
		{"single 302", []int{302}, ""},
		{"single 307", []int{307}, ""},
		{"single 303", []int{303}, ""},
		{"permanent then temporary", []int{301, 302}, "/1"},
		{"temporary then permanent", []int{302, 301}, ""},
		{"permanent, temporary, permanent", []int{301, 302, 301}, "/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := chain(t, tt.statuses...)
			c := newClient(t, Options{}, s)
			res, err := c.Fetch(context.Background(), Request{URL: s.URL + "/0"})
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if want := fmt.Sprintf("%s/%d", s.URL, len(tt.statuses)); res.URL != want {
				t.Errorf("URL %q, want %q", res.URL, want)
			}
			want := ""
			if tt.permanent != "" {
				want = s.URL + tt.permanent
			}
			if res.PermanentURL != want {
				t.Errorf("PermanentURL %q, want %q", res.PermanentURL, want)
			}
			if string(res.Body) != "end" {
				t.Errorf("body %q", res.Body)
			}
		})
	}
}

func TestRedirectLimit(t *testing.T) {
	tests := []struct {
		name      string
		redirects int
		params    Params
		ok        bool
	}{
		{"default allows four", 4, Params{}, true},
		{"default refuses five", 5, Params{}, false},
		{"feed limit allows", 6, Params{MaxRedirects: 6}, true},
		{"feed limit refuses", 3, Params{MaxRedirects: 2}, false},
		{"unlimited is capped", redirectsCap, Params{MaxRedirects: -1}, true},
		{"unlimited over the cap", redirectsCap + 1, Params{MaxRedirects: -1}, false},
		{"redirects off", 1, Params{NoRedirects: true}, false},
		{"redirects off, none met", 0, Params{NoRedirects: true}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statuses := make([]int, tt.redirects)
			for i := range statuses {
				statuses[i] = http.StatusFound
			}
			s := chain(t, statuses...)
			c := newClient(t, Options{}, s)
			_, err := c.Fetch(context.Background(), Request{URL: s.URL + "/0", Params: tt.params})
			if tt.ok && err != nil {
				t.Errorf("Fetch: %v", err)
			}
			if !tt.ok && !errors.Is(err, ErrTooManyRedirects) {
				t.Errorf("Fetch: %v, want ErrTooManyRedirects", err)
			}
		})
	}
}

func TestRedirectToOtherSchemeIsRefused(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "file:///etc/passwd")
		w.WriteHeader(http.StatusFound)
	})
	c := newClient(t, Options{}, s)
	if _, err := c.Fetch(context.Background(), Request{URL: s.URL}); !errors.Is(err, ErrBadURL) {
		t.Errorf("Fetch: %v, want ErrBadURL", err)
	}
	for _, raw := range []string{"ftp://example.org/feed", "example.org/feed", "http://", ""} {
		if _, err := c.Fetch(context.Background(), Request{URL: raw}); !errors.Is(err, ErrBadURL) {
			t.Errorf("Fetch(%q): %v, want ErrBadURL", raw, err)
		}
	}
}

func TestRedirectAcrossOriginsDropsCredentials(t *testing.T) {
	var got http.Header
	target := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() })
	source := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, target.URL+"/landed", http.StatusFound)
		case "/here":
			http.Redirect(w, r, "/landed", http.StatusFound)
		default:
			got = r.Header.Clone()
		}
	})
	c := newClient(t, Options{}, source, target)
	params := Params{
		BasicAuth: "alice:secret",
		Cookie:    "session=1",
		Header:    http.Header{"X-Api-Key": {"k"}, "Cookie": {"extra=2"}},
	}

	if _, err := c.Fetch(context.Background(), Request{URL: source.URL + "/here", Params: params}); err != nil {
		t.Fatalf("same origin: %v", err)
	}
	if user, password, ok := basicAuth(got); !ok || user != "alice" || password != "secret" {
		t.Errorf("same origin: credentials %q:%q, sent %v", user, password, ok)
	}
	if cookies := strings.Join(got.Values("Cookie"), "; "); cookies != "extra=2; session=1" {
		t.Errorf("same origin: cookies %q", cookies)
	}

	if _, err := c.Fetch(context.Background(), Request{URL: source.URL + "/away", Params: params}); err != nil {
		t.Fatalf("other origin: %v", err)
	}
	if got.Get("Authorization") != "" || got.Get("Cookie") != "" {
		t.Errorf("other origin: credentials leaked: %v", got)
	}
	if got.Get("X-Api-Key") != "k" {
		t.Errorf("other origin: custom header lost: %v", got)
	}

	// The same for credentials the feed carries as a header of its own.
	bearer := Params{Header: http.Header{"Authorization": {"Bearer token"}}}
	if _, err := c.Fetch(context.Background(), Request{URL: source.URL + "/here", Params: bearer}); err != nil {
		t.Fatalf("same origin, header: %v", err)
	}
	if got.Get("Authorization") != "Bearer token" {
		t.Errorf("same origin: Authorization %q", got.Get("Authorization"))
	}
	if _, err := c.Fetch(context.Background(), Request{URL: source.URL + "/away", Params: bearer}); err != nil {
		t.Fatalf("other origin, header: %v", err)
	}
	if got.Get("Authorization") != "" {
		t.Errorf("other origin: Authorization header leaked: %v", got)
	}
}

func basicAuth(h http.Header) (string, string, bool) {
	r := http.Request{Header: h}
	return r.BasicAuth()
}

func TestAuthorizationHeaderReplacesBasicAuth(t *testing.T) {
	var got http.Header
	s := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() })
	c := newClient(t, Options{}, s)
	params := Params{BasicAuth: "alice:secret", Header: http.Header{"Authorization": {"Bearer token"}}}
	if _, err := c.Fetch(context.Background(), Request{URL: s.URL, Params: params}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if auth := got.Values("Authorization"); len(auth) != 1 || auth[0] != "Bearer token" {
		t.Errorf("Authorization %q", auth)
	}
}

func TestRedirectOfPost(t *testing.T) {
	type seen struct{ method, body, contentType string }
	for _, tt := range []struct {
		status int
		want   seen
	}{
		{http.StatusMovedPermanently, seen{"GET", "", ""}},
		{http.StatusFound, seen{"GET", "", ""}},
		{http.StatusSeeOther, seen{"GET", "", ""}},
		{http.StatusTemporaryRedirect, seen{"POST", `{"q":1}`, "application/json"}},
		{http.StatusPermanentRedirect, seen{"POST", `{"q":1}`, "application/json"}},
	} {
		t.Run(fmt.Sprint(tt.status), func(t *testing.T) {
			var first, last seen
			s := serve(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				got := seen{r.Method, string(body), r.Header.Get("Content-Type")}
				if r.URL.Path == "/start" {
					first = got
					http.Redirect(w, r, "/end", tt.status)
					return
				}
				last = got
			})
			c := newClient(t, Options{}, s)
			params := Params{Post: true, PostBody: `{"q":1}`, Header: http.Header{"Content-Type": {"application/json"}}}
			if _, err := c.Fetch(context.Background(), Request{URL: s.URL + "/start", Params: params}); err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if want := (seen{"POST", `{"q":1}`, "application/json"}); first != want {
				t.Errorf("first request %+v, want %+v", first, want)
			}
			if last != tt.want {
				t.Errorf("request after redirect %+v, want %+v", last, tt.want)
			}
		})
	}
}

func TestPostDefaultsToFormContentType(t *testing.T) {
	var contentType, body string
	s := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		contentType, body = r.Header.Get("Content-Type"), string(b)
	})
	c := newClient(t, Options{}, s)
	if _, err := c.Fetch(context.Background(), Request{URL: s.URL, Params: Params{Post: true, PostBody: "a=1&b=2"}}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if contentType != "application/x-www-form-urlencoded" || body != "a=1&b=2" {
		t.Errorf("Content-Type %q, body %q", contentType, body)
	}
}

func TestCookieEngineKeepsCookiesAlongRedirects(t *testing.T) {
	for _, engine := range []bool{true, false} {
		var cookie string
		s := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/login" {
				http.SetCookie(w, &http.Cookie{Name: "pass", Value: "granted", Path: "/"})
				http.Redirect(w, r, "/feed", http.StatusFound)
				return
			}
			cookie = r.Header.Get("Cookie")
		})
		c := newClient(t, Options{}, s)
		if _, err := c.Fetch(context.Background(), Request{URL: s.URL + "/login", Params: Params{CookieEngine: engine}}); err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		want := ""
		if engine {
			want = "pass=granted"
		}
		if cookie != want {
			t.Errorf("cookie engine %v: cookie %q, want %q", engine, cookie, want)
		}
	}
}

func TestStatusErrors(t *testing.T) {
	for _, status := range []int{204, 400, 401, 403, 404, 410, 500} {
		s := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		c := newClient(t, Options{}, s)
		_, err := c.Fetch(context.Background(), Request{URL: s.URL})
		var se *StatusError
		if !errors.As(err, &se) || se.Code != status {
			t.Errorf("status %d: %v", status, err)
		}
	}
}

func TestRedirectStatusWithoutLocationIsAnError(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) })
	c := newClient(t, Options{}, s)
	_, err := c.Fetch(context.Background(), Request{URL: s.URL})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusFound {
		t.Errorf("Fetch: %v", err)
	}
}

func TestRetryAfterPausesHost(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var hits atomic.Int32
			s := serve(t, func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					w.Header().Set("Retry-After", "120")
					w.WriteHeader(status)
				}
			})
			other := serve(t, func(http.ResponseWriter, *http.Request) {})
			c := newClient(t, Options{}, s, other)
			now := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
			c.now = func() time.Time { return now }

			_, err := c.Fetch(context.Background(), Request{URL: s.URL + "/a"})
			var se *StatusError
			if !errors.As(err, &se) || se.Code != status || se.RetryAfter != 120*time.Second {
				t.Fatalf("first Fetch: %v, pause %v", err, se)
			}

			// Another document of the same host is not requested either.
			now = now.Add(119 * time.Second)
			_, err = c.Fetch(context.Background(), Request{URL: s.URL + "/b"})
			var ra *RetryAfterError
			if !errors.As(err, &ra) {
				t.Fatalf("Fetch during the pause: %v", err)
			}
			if want := time.Date(2026, 10, 6, 12, 2, 0, 0, time.UTC); !ra.Until.Equal(want) || ra.Host != hostOf(s) || ra.Left != time.Second {
				t.Errorf("pause of %q until %v, want %q until %v", ra.Host, ra.Until, hostOf(s), want)
			}
			if hits.Load() != 1 {
				t.Errorf("%d requests reached the host during the pause", hits.Load()-1)
			}
			if _, err := c.Fetch(context.Background(), Request{URL: other.URL}); err != nil {
				t.Errorf("another host during the pause: %v", err)
			}

			now = now.Add(time.Second)
			if _, err := c.Fetch(context.Background(), Request{URL: s.URL + "/b"}); err != nil {
				t.Errorf("Fetch after the pause: %v", err)
			}
			if hits.Load() != 2 {
				t.Errorf("%d requests in total, want 2", hits.Load())
			}
		})
	}
}

func TestRetryAfterValues(t *testing.T) {
	now := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		header string
		want   time.Duration
	}{
		{"60", time.Minute},
		{" 60 ", time.Minute},
		{"0", 0},
		{"Tue, 06 Oct 2026 12:30:00 GMT", 30 * time.Minute},
		{"", retryAfterDefault},
		{"soon", retryAfterDefault},
		{"-5", retryAfterDefault},
		{"999999999", retryAfterMax},
		{"4294967296", retryAfterMax},
		{"99999999999999999999999", retryAfterDefault},
		{"Fri, 06 Nov 2026 12:00:00 GMT", retryAfterMax},
	}
	for _, tt := range tests {
		c := newClient(t, Options{})
		c.now = func() time.Time { return now }
		c.pause("host", tt.header)
		until := c.retryAfter["host"]
		if got := until.Sub(now); got != tt.want {
			t.Errorf("Retry-After %q: pause of %v, want %v", tt.header, got, tt.want)
		}
	}
}

func TestInternalAddressesAreRefused(t *testing.T) {
	var hits atomic.Int32
	s := serve(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	u, _ := url.Parse(s.URL)

	refused := func(name string, allowlist ...string) {
		t.Helper()
		c := newClient(t, Options{Allowlist: allowlist})
		if _, err := c.Fetch(context.Background(), Request{URL: s.URL}); !errors.Is(err, ErrForbiddenAddress) {
			t.Errorf("%s: %v, want ErrForbiddenAddress", name, err)
		}
	}
	allowed := func(name, target string, allowlist ...string) {
		t.Helper()
		c := newClient(t, Options{Allowlist: allowlist})
		if _, err := c.Fetch(context.Background(), Request{URL: target}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	refused("empty allowlist")
	refused("another port", "127.0.0.1:1")
	refused("another range", "10.0.0.0/8")
	refused("another name", "localhost:1")
	if hits.Load() != 0 {
		t.Fatalf("%d requests reached a refused address", hits.Load())
	}
	allowed("ip:port", s.URL, u.Host)
	allowed("range", s.URL, "127.0.0.0/8")
	allowed("everything", s.URL, "*")
	allowed("name:port", "http://localhost:"+u.Port(), "LOCALHOST:"+u.Port())

	if _, err := New(Options{Allowlist: []string{"10.0.0.0/40"}}); err == nil {
		t.Error("a malformed range in the allowlist was accepted")
	}
}

func TestRedirectToInternalAddressIsRefused(t *testing.T) {
	var hits atomic.Int32
	inner := serve(t, func(http.ResponseWriter, *http.Request) { hits.Add(1) })
	outer := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inner.URL+"/admin", http.StatusFound)
	})
	c := newClient(t, Options{}, outer)
	if _, err := c.Fetch(context.Background(), Request{URL: outer.URL}); !errors.Is(err, ErrForbiddenAddress) {
		t.Errorf("Fetch: %v, want ErrForbiddenAddress", err)
	}
	if hits.Load() != 0 {
		t.Error("the redirect target was requested")
	}
}

func TestGuardAddresses(t *testing.T) {
	g, err := newGuard([]string{"192.168.1.0/24", "10.0.0.5:8080", "[fd00::1]:443", "[::a00:2]:80", "fec0:0:0:5::/64", "3fff:1::/32"})
	if err != nil {
		t.Fatalf("newGuard: %v", err)
	}
	tests := []struct {
		address string
		allowed bool
	}{
		{"93.184.216.34:80", true},
		{"[2606:2800:220:1:248:1893:25c8:1946]:443", true},
		{"127.0.0.1:80", false},
		{"0.0.0.0:80", false},
		{"10.1.2.3:80", false},
		{"172.16.0.1:80", false},
		{"172.32.0.1:80", true},
		{"192.168.0.1:80", false},
		{"169.254.169.254:80", false},
		{"100.64.0.1:80", false},
		{"224.0.0.1:80", false},
		{"255.255.255.255:80", false},
		{"[::1]:80", false},
		{"[::]:80", false},
		{"[fe80::1%eth0]:80", false},
		{"[fc00::1]:80", false},
		{"[ff02::1]:80", false},
		{"192.0.0.8:80", false},
		{"192.0.2.1:80", false},
		{"198.18.0.1:80", false},
		{"198.19.255.254:80", false},
		{"198.20.0.1:80", true},
		{"198.51.100.1:80", false},
		{"203.0.113.1:80", false},
		{"[2001:db8::1]:80", false},
		{"[100::1]:80", false},
		{"[2001:2::1]:80", false},
		{"[3fff::1]:80", false},
		{"[3fff:1::1]:80", true},
		{"[5f00::1]:80", false},
		{"[::ffff:0:0:1]:80", false},
		// IPv4 inside IPv6.
		{"[::ffff:127.0.0.1]:80", false},
		{"[::ffff:93.184.216.34]:80", true},
		{"[64:ff9b::7f00:1]:80", false},
		{"[64:ff9b::a00:1]:80", false},
		{"[64:ff9b::5db8:d822]:80", true},
		{"[64:ff9b:1::1]:80", false},
		{"[2002:7f00:1::1]:80", false},
		{"[2002:c000:201::1]:80", false},
		{"[2002:5db8:d822::1]:80", true},
		{"[2001:0:4136:e378:8000:63bf:3fff:fdd2]:80", false},
		{"[2001:4860:4860::8888]:80", true},
		// IPv4-compatible and site-local ranges.
		{"[::7f00:1]:80", false},
		{"[::a00:1]:80", false},
		{"[::192.168.1.1]:80", false},
		{"[::5db8:d822]:80", false},
		{"[::1:0:0]:80", true},
		{"[::1:0:0:0]:80", true},
		{"[fec0::1]:80", false},
		{"[feff:ffff::1]:80", false},
		{"[fe80::1]:80", false},
		{"[2600::1]:80", true},
		// The allowlist.
		{"192.168.1.20:80", true},
		{"[::ffff:192.168.1.20]:80", true},
		{"192.168.2.20:80", false},
		{"10.0.0.5:8080", true},
		{"10.0.0.5:80", false},
		{"[fd00::1]:443", true},
		{"[fd00::1]:80", false},
		{"[::a00:2]:80", true},
		{"[::a00:2]:81", false},
		{"[fec0:0:0:5::7]:80", true},
		{"[fec0:0:0:6::7]:80", false},
	}
	for _, tt := range tests {
		ap, err := netip.ParseAddrPort(tt.address)
		if err != nil {
			t.Fatalf("%s: %v", tt.address, err)
		}
		if got := g.allowed(ap); got != tt.allowed {
			t.Errorf("%s: allowed %v, want %v", tt.address, got, tt.allowed)
		}
	}
}

func TestBodySizeLimit(t *testing.T) {
	const limit = 1024
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &n)
		body := strings.Repeat("a", n)
		if r.URL.Query().Has("gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			_, _ = io.WriteString(zw, body)
			_ = zw.Close()
			return
		}
		_, _ = io.WriteString(w, body)
	})
	c := newClient(t, Options{MaxBodySize: limit}, s)

	for _, target := range []string{"/1024", "/1024?gzip"} {
		res, err := c.Fetch(context.Background(), Request{URL: s.URL + target})
		if err != nil || len(res.Body) != limit {
			t.Errorf("%s: %v, want a body of %d bytes", target, err, limit)
		}
	}
	// The compressed body of the second request is a few dozen bytes: the
	// limit counts what it unpacks to.
	for _, target := range []string{"/1025", "/1000000?gzip"} {
		if _, err := c.Fetch(context.Background(), Request{URL: s.URL + target}); !errors.Is(err, ErrBodyTooLarge) {
			t.Errorf("%s: %v, want ErrBodyTooLarge", target, err)
		}
	}
}

func TestTimeout(t *testing.T) {
	release := make(chan struct{})
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/body" {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)

	c := newClient(t, Options{Timeout: 50 * time.Millisecond}, s)
	for _, path := range []string{"/headers", "/body"} {
		if _, err := c.Fetch(context.Background(), Request{URL: s.URL + path}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v, want a deadline error", path, err)
		}
	}

	// The feed's own timeout replaces the client's.
	slow := newClient(t, Options{Timeout: 3 * time.Second}, s)
	start := time.Now()
	_, err := slow.Fetch(context.Background(), Request{URL: s.URL, Params: Params{Timeout: 50 * time.Millisecond}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Errorf("feed timeout: %v after %v, want a deadline error after 50ms", err, time.Since(start))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := slow.Fetch(ctx, Request{URL: s.URL}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled context: %v", err)
	}
}

func TestHostConcurrency(t *testing.T) {
	const limit, requests = 2, 8
	var (
		mu                sync.Mutex
		inFlight, highest int
	)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release() // lets the handlers go when the test fails midway
	handler := func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		inFlight++
		highest = max(highest, inFlight)
		mu.Unlock()
		<-gate
		mu.Lock()
		inFlight--
		mu.Unlock()
	}
	a, b := serve(t, handler), serve(t, handler)
	c := newClient(t, Options{HostConcurrency: limit}, a, b)

	var wg sync.WaitGroup
	for i := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Fetch(context.Background(), Request{URL: fmt.Sprintf("%s/%d", a.URL, i)}); err != nil {
				t.Errorf("Fetch: %v", err)
			}
		}()
	}
	// The limit is per host: with host a saturated, host b still answers.
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return inFlight >= limit })
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := c.Fetch(context.Background(), Request{URL: b.URL}); err != nil {
			t.Errorf("Fetch of the other host: %v", err)
		}
	}()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return inFlight >= limit+1 })
	// Requests over the limit, if the client let any through, arrive now.
	time.Sleep(50 * time.Millisecond)
	release()
	wg.Wait()

	if highest != limit+1 {
		t.Errorf("%d requests in flight at most, want %d to one host and 1 to the other", highest, limit)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWaitingForHostSlotHonoursContext(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	s := serve(t, func(http.ResponseWriter, *http.Request) {
		started <- struct{}{}
		<-gate
	})
	defer close(gate)
	c := newClient(t, Options{HostConcurrency: 1}, s)

	go func() { _, _ = c.Fetch(context.Background(), Request{URL: s.URL}) }()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Fetch(ctx, Request{URL: s.URL}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Fetch: %v, want a deadline error", err)
	}
}

func TestProxy(t *testing.T) {
	var requested string
	proxy := serve(t, func(w http.ResponseWriter, r *http.Request) {
		requested = r.URL.String()
		_, _ = io.WriteString(w, "via proxy")
	})
	proxyURL, _ := url.Parse(proxy.URL)

	// The feed host does not exist: only the proxy is connected to.
	const target = "http://feeds.freshgo.test/atom.xml"
	c := newClient(t, Options{}, proxy)
	res, err := c.Fetch(context.Background(), Request{URL: target, Params: Params{Proxy: proxyURL}})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if string(res.Body) != "via proxy" || requested != target {
		t.Errorf("body %q, proxy was asked for %q", res.Body, requested)
	}

	guarded := newClient(t, Options{})
	_, err = guarded.Fetch(context.Background(), Request{URL: target, Params: Params{Proxy: proxyURL}})
	if !errors.Is(err, ErrForbiddenAddress) {
		t.Errorf("proxy on an internal address: %v, want ErrForbiddenAddress", err)
	}

	// A pause the proxy asked for holds for requests through it, not for direct ones.
	direct := serve(t, func(http.ResponseWriter, *http.Request) {})
	busy := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) })
	busyURL, _ := url.Parse(busy.URL)
	both := newClient(t, Options{}, direct, busy)
	_, _ = both.Fetch(context.Background(), Request{URL: direct.URL, Params: Params{Proxy: busyURL}})
	var ra *RetryAfterError
	if _, err := both.Fetch(context.Background(), Request{URL: direct.URL, Params: Params{Proxy: busyURL}}); !errors.As(err, &ra) {
		t.Errorf("second request through a proxy that answered 429: %v", err)
	}
	if _, err := both.Fetch(context.Background(), Request{URL: direct.URL}); err != nil {
		t.Errorf("direct request during the proxy's pause: %v", err)
	}

	socks4, _ := url.Parse("socks4://" + proxyURL.Host)
	_, err = c.Fetch(context.Background(), Request{URL: target, Params: Params{Proxy: socks4}})
	if !errors.Is(err, ErrUnsupportedProxy) {
		t.Errorf("SOCKS4 proxy: %v, want ErrUnsupportedProxy", err)
	}
}

// The proxy of the installation takes the requests that name none, and is
// connected to though it is on an internal address.
func TestInstallationProxy(t *testing.T) {
	var requested []string
	proxy := serve(t, func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.String())
		_, _ = io.WriteString(w, "via the installation")
	})
	own := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "via its own") })
	direct := serve(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "direct") })
	ownURL, _ := url.Parse(own.URL)

	set := proxy.URL
	var (
		failure    error
		chosenOnly bool
	)
	installation := func(context.Context) (InstallationProxy, error) {
		if failure != nil {
			return InstallationProxy{}, failure
		}
		address, err := ParseProxy(set)
		return InstallationProxy{URL: address, ChosenOnly: chosenOnly}, err
	}
	// Neither proxy is on the allowlist: only that of the feed is refused.
	c := newClient(t, Options{Proxy: installation}, direct)
	body := func(req Request) string {
		t.Helper()
		res, err := c.Fetch(context.Background(), req)
		if err != nil {
			t.Fatalf("Fetch %s: %v", req.URL, err)
		}
		return string(res.Body)
	}

	const target = "http://feeds.freshgo.test/atom.xml"
	if got := body(Request{URL: target}); got != "via the installation" || len(requested) != 1 || requested[0] != target {
		t.Errorf("a request without a proxy: %q, the proxy was asked for %q", got, requested)
	}
	if got := body(Request{URL: direct.URL, Params: Params{Direct: true}}); got != "direct" {
		t.Errorf("a request set to go direct: %q", got)
	}
	if _, err := c.Fetch(context.Background(), Request{URL: target, Params: Params{Proxy: ownURL}}); !errors.Is(err, ErrForbiddenAddress) {
		t.Errorf("a proxy of the feed on an internal address: %v, want ErrForbiddenAddress", err)
	}
	allowed := newClient(t, Options{Proxy: installation}, own)
	if res, err := allowed.Fetch(context.Background(), Request{URL: target, Params: Params{Proxy: ownURL}}); err != nil || string(res.Body) != "via its own" {
		t.Errorf("a request with a proxy of its own: %v, %v", res, err)
	}
	// A request that chose the proxy goes through it, as every other does.
	if got := body(Request{URL: target, Params: Params{Installation: true}}); got != "via the installation" {
		t.Errorf("a request that chose the proxy of the installation: %q", got)
	}

	// A proxy for chosen requests only: the others go directly, their own
	// proxy and "direct" are what they were.
	chosenOnly = true
	if got := body(Request{URL: direct.URL}); got != "direct" {
		t.Errorf("a request without a choice, the proxy being for chosen ones: %q", got)
	}
	if got := body(Request{URL: target, Params: Params{Installation: true}}); got != "via the installation" {
		t.Errorf("a request that chose the proxy, the proxy being for chosen ones: %q", got)
	}
	if got := body(Request{URL: direct.URL, Params: Params{Direct: true}}); got != "direct" {
		t.Errorf("a request set to go direct, the proxy being for chosen ones: %q", got)
	}
	if res, err := allowed.Fetch(context.Background(), Request{URL: target, Params: Params{Proxy: ownURL}}); err != nil || string(res.Body) != "via its own" {
		t.Errorf("a request with a proxy of its own, the proxy being for chosen ones: %v, %v", res, err)
	}
	chosenOnly = false

	// The setting is read anew for every request.
	set = ""
	if got := body(Request{URL: direct.URL}); got != "direct" {
		t.Errorf("after the proxy was taken away: %q", got)
	}
	// A request that chose the proxy does not go directly when there is
	// none, whomever it would be for, nor in a client that is told of none.
	for _, only := range []bool{false, true} {
		chosenOnly = only
		if _, err := c.Fetch(context.Background(), Request{URL: direct.URL, Params: Params{Installation: true}}); !errors.Is(err, ErrNoInstallationProxy) {
			t.Errorf("a request that chose a proxy there is not (for chosen only: %v): %v, want ErrNoInstallationProxy", only, err)
		}
	}
	chosenOnly = false
	if _, err := newClient(t, Options{}, direct).Fetch(context.Background(), Request{URL: direct.URL, Params: Params{Installation: true}}); !errors.Is(err, ErrNoInstallationProxy) {
		t.Errorf("a request that chose a proxy in a client without one: %v, want ErrNoInstallationProxy", err)
	}
	failure = errors.New("no database")
	if _, err := c.Fetch(context.Background(), Request{URL: direct.URL}); !errors.Is(err, failure) {
		t.Errorf("a setting that cannot be read: %v", err)
	}
}

func TestParseProxy(t *testing.T) {
	for address, want := range map[string]string{
		"":                                  "",
		"  ":                                "",
		" http://proxy.example:3128 ":       "http://proxy.example:3128",
		"https://proxy.example":             "https://proxy.example",
		"socks5://127.0.0.1:1080":           "socks5://127.0.0.1:1080",
		"socks5h://bob:secret@[fd00::1]:99": "socks5h://bob:secret@[fd00::1]:99",
	} {
		got, err := ParseProxy(address)
		if err != nil || (got == nil) != (want == "") || (got != nil && got.String() != want) {
			t.Errorf("ParseProxy(%q) = %v, %v; want %q", address, got, err, want)
		}
	}
	for _, address := range []string{"proxy.example:3128", "127.0.0.1", "http://", "socks4://127.0.0.1:1080", "ftp://proxy.example", "http://bad host"} {
		if got, err := ParseProxy(address); err == nil {
			t.Errorf("ParseProxy(%q) = %v, want an error", address, got)
		}
	}
}

func TestInsecureSkipsCertificateCheck(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	s.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
	s.StartTLS()
	t.Cleanup(s.Close)
	c := newClient(t, Options{}, s)

	if _, err := c.Fetch(context.Background(), Request{URL: s.URL}); err == nil {
		t.Error("a self-signed certificate was accepted")
	}
	res, err := c.Fetch(context.Background(), Request{URL: s.URL, Params: Params{Insecure: true}})
	if err != nil || string(res.Body) != "ok" {
		t.Errorf("Insecure: %v", err)
	}
	// The setting of one feed does not leak into the requests of another.
	if _, err := c.Fetch(context.Background(), Request{URL: s.URL}); err == nil {
		t.Error("a self-signed certificate was accepted after an insecure request")
	}
}

func TestErrorsDoNotRevealPasswords(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	c := newClient(t, Options{}, s)
	target := strings.Replace(s.URL, "http://", "http://alice:hunter2@", 1)
	_, err := c.Fetch(context.Background(), Request{URL: target})
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error: %v", err)
	}
}

func TestStatusErrorRedactsURLAndSendsConfiguredRequest(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/synthetic-path" || r.URL.RawQuery != "key=synthetic-query" {
			t.Error("request did not include its configured path and query")
		}
		user, password, ok := r.BasicAuth()
		if !ok || user != "reader" || password != "synthetic-password" {
			t.Error("request did not include its configured Basic Auth")
		}
		w.WriteHeader(http.StatusNotFound)
	})
	c := newClient(t, Options{}, s)
	target := strings.Replace(s.URL, "http://", "http://reader:synthetic-password@", 1) + "/synthetic-path?key=synthetic-query"
	_, err := c.Fetch(context.Background(), Request{URL: target})
	var status *StatusError
	if !errors.As(err, &status) || status.Code != http.StatusNotFound {
		t.Fatalf("Fetch: %v, want HTTP status 404", err)
	}
	if strings.Contains(err.Error(), "synthetic-") || strings.Contains(err.Error(), "reader") {
		t.Errorf("error exposed URL credentials or request target: %v", err)
	}
}

func TestTransportErrorRedactsURL(t *testing.T) {
	s := serve(t, func(http.ResponseWriter, *http.Request) {})
	c := newClient(t, Options{}, s)
	target := strings.Replace(s.URL, "http://", "http://reader:synthetic-password@", 1) + "/feed?key=synthetic-query"
	s.Close()

	_, err := c.Fetch(context.Background(), Request{URL: target})
	if err == nil {
		t.Fatal("Fetch succeeded after the test server closed")
	}
	if strings.Contains(err.Error(), "synthetic-password") || strings.Contains(err.Error(), "synthetic-query") {
		t.Errorf("error exposed URL credentials or query: %v", err)
	}
}

func TestInvalidRedirectLocationRedactsLocation(t *testing.T) {
	s := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://reader:synthetic-password@%zz.invalid/feed?key=synthetic-query")
		w.WriteHeader(http.StatusFound)
	})
	c := newClient(t, Options{}, s)

	_, err := c.Fetch(context.Background(), Request{URL: s.URL})
	if !errors.Is(err, ErrBadURL) {
		t.Fatalf("Fetch: %v, want ErrBadURL", err)
	}
	if strings.Contains(err.Error(), "synthetic-password") || strings.Contains(err.Error(), "synthetic-query") {
		t.Errorf("error exposed redirect credentials or query: %v", err)
	}
}

// An address that something other than the client is to request, a
// browser, is held to the address rules of a request.
func TestAllowed(t *testing.T) {
	c, err := New(Options{Allowlist: []string{"127.0.0.1:8081", "10.1.0.0/16", "intranet.example:443"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, address := range []string{
		"https://93.184.216.34/article",  // a public address
		"http://127.0.0.1:8081/page",     // an internal one the allowlist names with its port
		"https://10.1.2.3/",              // one inside a range of the allowlist
		"https://intranet.example/a?b=c", // a name the allowlist takes whatever it resolves to
		"https://INTRANET.example:443/a",
	} {
		if err := c.Allowed(ctx, address); err != nil {
			t.Errorf("%s: %v, want it allowed", address, err)
		}
	}
	for _, address := range []string{
		"http://127.0.0.1/",       // internal
		"http://127.0.0.1:8082/",  // another port than the allowlist names
		"http://localhost/",       // a name that resolves to an internal address
		"http://[::1]:8081/",      // internal, by IPv6
		"https://10.2.0.1/",       // outside the range
		"http://169.254.169.254/", // link-local
		"file:///etc/passwd",      // not a page of the web
		"javascript:alert(1)",
		"http:///nowhere",
		"https://host.example:99999/", // no such port
		"::",
	} {
		if err := c.Allowed(ctx, address); !errors.Is(err, ErrForbiddenAddress) {
			t.Errorf("%s: %v, want ErrForbiddenAddress", address, err)
		}
	}
	open, err := New(Options{Allowlist: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := open.Allowed(ctx, "http://127.0.0.1/"); err != nil {
		t.Errorf("with everything allowed: %v", err)
	}
	if err := open.Allowed(ctx, "ftp://127.0.0.1/"); !errors.Is(err, ErrForbiddenAddress) {
		t.Errorf("another scheme with everything allowed: %v, want ErrForbiddenAddress", err)
	}
}

func TestInternalSpecialUseRanges(t *testing.T) {
	for _, address := range []string{
		"192.88.99.0",
		"192.88.99.255",
		"100:0:0:1::",
		"100:0:0:1:ffff:ffff:ffff:ffff",
	} {
		ip := netip.MustParseAddr(address)
		if !internal(ip) {
			t.Errorf("internal(%s) = false, want true", address)
		}
	}
	for _, address := range []string{
		"192.88.98.255",
		"192.88.100.0",
		"100:0:0:2::",
	} {
		ip := netip.MustParseAddr(address)
		if internal(ip) {
			t.Errorf("internal(%s) = true, want false", address)
		}
	}
}

func TestSameSite(t *testing.T) {
	for _, tc := range []struct {
		request, site string
		want          bool
	}{
		{"https://example.org/a", "https://example.org/feed", true},
		{"https://EXAMPLE.org./a", "https://example.org/feed", true},
		{"https://www.example.org/a", "https://rss.example.org/feed", true},
		{"https://example.org/a", "https://rss.example.org/feed", true},
		{"https://example.org:8443/a", "http://example.org/feed", true},
		{"https://blog.example.co.uk/a", "https://www.example.co.uk/feed", true},
		{"https://münchen.example/a", "https://xn--mnchen-3ya.example/feed", true},
		{"https://example.org/a", "https://example.com/feed", false},
		{"https://example.org/a", "https://notexample.org/feed", false},
		{"https://a.example.co.uk/a", "https://b.example.org/feed", false},
		// A public suffix is shared by unrelated websites.
		{"https://one.github.io/a", "https://two.github.io/feed", false},
		{"https://one.co.uk/a", "https://two.co.uk/feed", false},
		{"http://localhost/a", "http://localhost/feed", true},
		{"http://localhost/a", "http://other.localhost/feed", false},
		{"http://10.0.0.1/a", "http://10.0.0.1:8080/feed", true},
		{"http://10.0.0.1/a", "http://10.0.0.2/feed", false},
		{"http://127.0.0.1/a", "http://localhost/feed", false},
		{"https://example.org/a", "::not a url", false},
	} {
		u, err := url.Parse(tc.request)
		if err != nil {
			t.Fatal(err)
		}
		if got := sameSite(u, tc.site); got != tc.want {
			t.Errorf("sameSite(%s, %s) = %v, want %v", tc.request, tc.site, got, tc.want)
		}
	}
}

// F4: the settings that identify the user go to the website of the feed only,
// from the first request on; the proxy-independent settings go everywhere.
func TestCredentialsGoToTheWebsiteOfTheFeedOnly(t *testing.T) {
	var got http.Header
	s := serve(t, func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() })
	// The same listener, named another way, is another website.
	other := "http://localhost:" + strings.TrimPrefix(hostOf(s), "127.0.0.1:")
	c := newClient(t, Options{Allowlist: []string{strings.TrimPrefix(other, "http://")}}, s)
	params := Params{
		BasicAuth: "alice:secret",
		Cookie:    "session=secret",
		Header:    http.Header{"X-Token": {"t0ken"}},
		UserAgent: "special/1",
	}

	if _, err := c.Fetch(context.Background(), Request{URL: s.URL, Params: params.OwnedBy(s.URL + "/feed")}); err != nil {
		t.Fatalf("own website: %v", err)
	}
	if got.Get("Authorization") == "" || got.Get("Cookie") != "session=secret" || got.Get("X-Token") != "t0ken" {
		t.Errorf("own website got %v; want the credentials", got)
	}

	if _, err := c.Fetch(context.Background(), Request{URL: other, Params: params.OwnedBy(s.URL + "/feed")}); err != nil {
		t.Fatalf("other website: %v", err)
	}
	if got.Get("Authorization") != "" || got.Get("Cookie") != "" || got.Get("X-Token") != "" {
		t.Errorf("other website got %v; want none of the credentials", got)
	}
	if got.Get("User-Agent") != "special/1" {
		t.Errorf("other website: User-Agent %q; the user agent of the feed stays", got.Get("User-Agent"))
	}

	// Without a website, as for the feed's own address, nothing is held back.
	if _, err := c.Fetch(context.Background(), Request{URL: other, Params: params}); err != nil {
		t.Fatalf("no website: %v", err)
	}
	if got.Get("Authorization") == "" || got.Get("Cookie") == "" || got.Get("X-Token") == "" {
		t.Errorf("request without a website got %v; want the credentials", got)
	}
}
